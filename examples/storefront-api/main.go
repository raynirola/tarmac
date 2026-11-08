// Acme storefront API: a JSON REST API over the shop's Postgres data, with product images in S3.
package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

//go:embed schema.sql
var schemaSQL string

const maxImageBytes = 10 << 20 // 10 MB

type server struct {
	db       *pgxpool.Pool
	s3       *minio.Client
	bucket   string
	apiToken string
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	port := envOr("PORT", "8080")
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL is required")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		log.Fatalf("DATABASE_URL: %v", err)
	}
	cfg.MaxConns = 5
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		log.Fatalf("postgres: %v", err)
	}
	defer db.Close()

	// Wait up to ~90s for Postgres (it may still be waking up), creating the schema once it answers.
	deadline := time.Now().Add(90 * time.Second)
	for attempt := 1; ; attempt++ {
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err = db.Exec(c, schemaSQL) // no arguments: sent as one simple-protocol batch, one transaction
		cancel()
		if err == nil {
			log.Print("postgres: connected, schema ready")
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			log.Fatalf("postgres: giving up after %d attempts: %v", attempt, err)
		}
		log.Printf("postgres: not ready (%v), retrying", err)
		time.Sleep(time.Duration(min(attempt, 5)) * time.Second)
	}

	s := &server{db: db, bucket: os.Getenv("S3_BUCKET"), apiToken: os.Getenv("API_TOKEN")}
	if s.s3, err = newS3(); err != nil {
		log.Printf("s3: %v (product images are disabled)", err)
	} else {
		for attempt := 1; attempt <= 30; attempt++ {
			c, cancel := context.WithTimeout(ctx, 5*time.Second)
			ok, err := s.s3.BucketExists(c, s.bucket)
			cancel()
			if err == nil && ok {
				log.Printf("s3: bucket %q reachable", s.bucket)
				break
			}
			if err == nil {
				err = fmt.Errorf("bucket %q does not exist", s.bucket)
			}
			log.Printf("s3: not ready (%v), retrying", err)
			if attempt == 30 || ctx.Err() != nil {
				log.Print("s3: still unavailable; starting anyway, /healthz reports it")
				break
			}
			time.Sleep(3 * time.Second)
		}
	}

	srv := &http.Server{
		Addr:              "0.0.0.0:" + port,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("storefront-api listening on %s", srv.Addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func newS3() (*minio.Client, error) {
	endpoint := os.Getenv("S3_ENDPOINT")
	if endpoint == "" || os.Getenv("S3_BUCKET") == "" {
		return nil, errors.New("S3_ENDPOINT and S3_BUCKET are not set")
	}
	secure := false
	host := endpoint
	if strings.Contains(endpoint, "://") {
		u, err := url.Parse(endpoint)
		if err != nil {
			return nil, fmt.Errorf("S3_ENDPOINT: %w", err)
		}
		host, secure = u.Host, u.Scheme == "https"
	}
	return minio.New(host, &minio.Options{
		Creds:        credentials.NewStaticV4(os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"), ""),
		Secure:       secure,
		Region:       envOr("AWS_DEFAULT_REGION", "us-east-1"),
		BucketLookup: minio.BucketLookupPath,
	})
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.docs)
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /products", s.listProducts)
	mux.HandleFunc("POST /products", s.write(s.createProduct))
	mux.HandleFunc("GET /products/{id}", s.getProduct)
	mux.HandleFunc("PUT /products/{id}", s.write(s.updateProduct))
	mux.HandleFunc("PATCH /products/{id}", s.write(s.updateProduct))
	mux.HandleFunc("GET /products/{id}/image", s.getImage)
	mux.HandleFunc("PUT /products/{id}/image", s.write(s.putImage))
	mux.HandleFunc("POST /products/{id}/image", s.write(s.putImage))
	mux.HandleFunc("GET /orders", s.listOrders)
	mux.HandleFunc("GET /orders/{id}", s.getOrder)
	mux.HandleFunc("GET /stats", s.stats)
	return logRequests(mux)
}

// ---------- helpers ----------

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type apiError struct {
	status int
	msg    string
}

func (e apiError) Error() string { return e.msg }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	var ae apiError
	if errors.As(err, &ae) {
		writeJSON(w, ae.status, map[string]string{"error": ae.msg})
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			writeJSON(w, http.StatusConflict, map[string]string{"error": "already exists: " + pgErr.Detail})
			return
		case "23514", "23502":
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "invalid value: " + pgErr.Message})
			return
		}
	}
	log.Printf("error: %v", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
}

func pathID(r *http.Request) (int, error) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 || id > 1<<31-1 {
		return 0, apiError{http.StatusNotFound, "not found"}
	}
	return id, nil
}

func queryInt(r *http.Request, name string, def, lo, hi int) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, apiError{http.StatusBadRequest, fmt.Sprintf("%s must be a whole number between %d and %d", name, lo, hi)}
	}
	return n, nil
}

// write guards a handler that changes data: when API_TOKEN is set, it needs "Authorization: Bearer <token>".
func (s *server) write(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.apiToken != "" {
			got, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.apiToken)) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="storefront-api"`)
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or wrong bearer token (Authorization: Bearer $API_TOKEN)"})
				return
			}
		}
		h(w, r)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		if r.URL.Path != "/healthz" {
			log.Printf("%s %s %d %s", r.Method, r.URL.RequestURI(), rec.status, time.Since(start).Round(time.Millisecond))
		}
	})
}

// ---------- health ----------

func (s *server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	checks := map[string]string{"postgres": "ok", "s3": "ok"}
	if err := s.db.Ping(ctx); err != nil {
		checks["postgres"] = "error: " + err.Error()
	}
	if s.s3 == nil {
		checks["s3"] = "error: not configured (S3_ENDPOINT, S3_BUCKET)"
	} else if ok, err := s.s3.BucketExists(ctx, s.bucket); err != nil {
		checks["s3"] = "error: " + err.Error()
	} else if !ok {
		checks["s3"] = fmt.Sprintf("error: bucket %q not found", s.bucket)
	}
	ok := checks["postgres"] == "ok" && checks["s3"] == "ok"
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{"ok": ok, "checks": checks})
}

// ---------- products ----------

type product struct {
	ID          int       `json:"id"`
	SKU         string    `json:"sku"`
	Name        string    `json:"name"`
	Category    string    `json:"category"`
	Description string    `json:"description"`
	PriceCents  int       `json:"price_cents"`
	Stock       int       `json:"stock"`
	ImageURL    *string   `json:"image_url"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

const productCols = "id, sku, name, category, description, price_cents, stock, image_key, created_at, updated_at"

func scanProduct(row pgx.Row) (product, error) {
	var p product
	var imageKey *string
	err := row.Scan(&p.ID, &p.SKU, &p.Name, &p.Category, &p.Description, &p.PriceCents, &p.Stock, &imageKey, &p.CreatedAt, &p.UpdatedAt)
	if imageKey != nil {
		u := fmt.Sprintf("/products/%d/image", p.ID)
		p.ImageURL = &u
	}
	return p, err
}

func (s *server) listProducts(w http.ResponseWriter, r *http.Request) {
	limit, err := queryInt(r, "limit", 100, 1, 500)
	if err != nil {
		fail(w, err)
		return
	}
	var where []string
	var args []any
	if c := r.URL.Query().Get("category"); c != "" {
		args = append(args, c)
		where = append(where, fmt.Sprintf("category = $%d", len(args)))
	}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		args = append(args, strings.ToLower(q))
		where = append(where, fmt.Sprintf("position($%d in lower(name || ' ' || category || ' ' || description || ' ' || sku)) > 0", len(args)))
	}
	if r.URL.Query().Get("in_stock") == "true" {
		where = append(where, "stock > 0")
	}
	sql := "SELECT " + productCols + " FROM products"
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	args = append(args, limit)
	sql += fmt.Sprintf(" ORDER BY id LIMIT $%d", len(args))
	rows, err := s.db.Query(r.Context(), sql, args...)
	if err != nil {
		fail(w, err)
		return
	}
	defer rows.Close()
	out := []product{}
	for rows.Next() {
		p, err := scanProduct(rows)
		if err != nil {
			fail(w, err)
			return
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"products": out, "count": len(out)})
}

func (s *server) getProduct(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err == nil {
		var p product
		p, err = scanProduct(s.db.QueryRow(r.Context(), "SELECT "+productCols+" FROM products WHERE id = $1", id))
		if err == nil {
			writeJSON(w, http.StatusOK, p)
			return
		}
	}
	fail(w, err)
}

type productInput struct {
	SKU         *string `json:"sku"`
	Name        *string `json:"name"`
	Category    *string `json:"category"`
	Description *string `json:"description"`
	PriceCents  *int    `json:"price_cents"`
	Stock       *int    `json:"stock"`
}

func decodeProduct(r *http.Request) (productInput, error) {
	var in productInput
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return in, apiError{http.StatusBadRequest, "invalid JSON body: " + err.Error()}
	}
	trim := func(p *string, max int, field string) error {
		if p == nil {
			return nil
		}
		*p = strings.TrimSpace(*p)
		if len(*p) > max {
			return apiError{http.StatusUnprocessableEntity, fmt.Sprintf("%s is longer than %d characters", field, max)}
		}
		return nil
	}
	for _, f := range []struct {
		p     *string
		max   int
		field string
	}{{in.SKU, 40, "sku"}, {in.Name, 120, "name"}, {in.Category, 60, "category"}, {in.Description, 2000, "description"}} {
		if err := trim(f.p, f.max, f.field); err != nil {
			return in, err
		}
	}
	if in.Name != nil && *in.Name == "" {
		return in, apiError{http.StatusUnprocessableEntity, "name cannot be empty"}
	}
	if in.SKU != nil && *in.SKU == "" {
		return in, apiError{http.StatusUnprocessableEntity, "sku cannot be empty"}
	}
	if in.PriceCents != nil && *in.PriceCents < 0 {
		return in, apiError{http.StatusUnprocessableEntity, "price_cents must be 0 or more"}
	}
	if in.Stock != nil && *in.Stock < 0 {
		return in, apiError{http.StatusUnprocessableEntity, "stock must be 0 or more"}
	}
	return in, nil
}

func (s *server) createProduct(w http.ResponseWriter, r *http.Request) {
	in, err := decodeProduct(r)
	if err != nil {
		fail(w, err)
		return
	}
	if in.Name == nil || in.PriceCents == nil {
		fail(w, apiError{http.StatusUnprocessableEntity, "name and price_cents are required"})
		return
	}
	sku := ""
	if in.SKU != nil {
		sku = *in.SKU
	} else {
		sku = fmt.Sprintf("API-%d", time.Now().UnixNano()%1_000_000_000)
	}
	cat, desc, stock := "General", "", 0
	if in.Category != nil && *in.Category != "" {
		cat = *in.Category
	}
	if in.Description != nil {
		desc = *in.Description
	}
	if in.Stock != nil {
		stock = *in.Stock
	}
	p, err := scanProduct(s.db.QueryRow(r.Context(),
		"INSERT INTO products (sku, name, category, description, price_cents, stock) VALUES ($1, $2, $3, $4, $5, $6) RETURNING "+productCols,
		sku, *in.Name, cat, desc, *in.PriceCents, stock))
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/products/%d", p.ID))
	writeJSON(w, http.StatusCreated, p)
}

func (s *server) updateProduct(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		fail(w, err)
		return
	}
	in, err := decodeProduct(r)
	if err != nil {
		fail(w, err)
		return
	}
	p, err := scanProduct(s.db.QueryRow(r.Context(), `UPDATE products SET
		sku = coalesce($2, sku), name = coalesce($3, name), category = coalesce($4, category),
		description = coalesce($5, description), price_cents = coalesce($6, price_cents), stock = coalesce($7, stock),
		updated_at = now()
		WHERE id = $1 RETURNING `+productCols,
		id, in.SKU, in.Name, in.Category, in.Description, in.PriceCents, in.Stock))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// ---------- product images (S3) ----------

func (s *server) putImage(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		fail(w, err)
		return
	}
	if s.s3 == nil {
		fail(w, apiError{http.StatusServiceUnavailable, "S3 is not configured"})
		return
	}
	var exists bool
	if err := s.db.QueryRow(r.Context(), "SELECT true FROM products WHERE id = $1", id).Scan(&exists); err != nil {
		fail(w, err)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxImageBytes+1<<20)
	var body io.Reader = r.Body
	ctype := r.Header.Get("Content-Type")
	if mt, _, _ := mime.ParseMediaType(ctype); mt == "multipart/form-data" {
		// curl -F image=@photo.jpg
		mr, err := r.MultipartReader()
		if err != nil {
			fail(w, apiError{http.StatusBadRequest, "bad multipart body: " + err.Error()})
			return
		}
		for {
			part, err := mr.NextPart()
			if err != nil {
				fail(w, apiError{http.StatusBadRequest, `multipart body needs a file field named "image"`})
				return
			}
			if part.FormName() == "image" || part.FileName() != "" {
				body, ctype = part, part.Header.Get("Content-Type")
				break
			}
		}
	}
	data, err := io.ReadAll(io.LimitReader(body, maxImageBytes+1))
	if err != nil {
		fail(w, apiError{http.StatusRequestEntityTooLarge, "image too large (max 10 MB)"})
		return
	}
	if len(data) > maxImageBytes {
		fail(w, apiError{http.StatusRequestEntityTooLarge, "image too large (max 10 MB)"})
		return
	}
	if len(data) == 0 {
		fail(w, apiError{http.StatusBadRequest, "empty body: send the image bytes (--data-binary @file) or multipart field \"image\""})
		return
	}
	mt, _, _ := mime.ParseMediaType(ctype)
	if !strings.HasPrefix(mt, "image/") {
		mt = http.DetectContentType(data)
	}
	if !strings.HasPrefix(mt, "image/") {
		fail(w, apiError{http.StatusUnsupportedMediaType, "that does not look like an image (got " + mt + ")"})
		return
	}
	key := fmt.Sprintf("products/%d/image", id)
	_, err = s.s3.PutObject(r.Context(), s.bucket, key, strings.NewReader(string(data)), int64(len(data)),
		minio.PutObjectOptions{ContentType: mt})
	if err != nil {
		log.Printf("s3 put %s: %v", key, err)
		fail(w, apiError{http.StatusBadGateway, "could not store the image in S3: " + err.Error()})
		return
	}
	p, err := scanProduct(s.db.QueryRow(r.Context(),
		"UPDATE products SET image_key = $2, image_type = $3, updated_at = now() WHERE id = $1 RETURNING "+productCols, id, key, mt))
	if err != nil {
		fail(w, err)
		return
	}
	log.Printf("stored image for product %d: %s, %d bytes", id, mt, len(data))
	writeJSON(w, http.StatusOK, map[string]any{"product": p, "bytes": len(data), "content_type": mt})
}

func (s *server) getImage(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		fail(w, err)
		return
	}
	var key, ctype *string
	if err := s.db.QueryRow(r.Context(), "SELECT image_key, image_type FROM products WHERE id = $1", id).Scan(&key, &ctype); err != nil {
		fail(w, err)
		return
	}
	if key == nil {
		fail(w, apiError{http.StatusNotFound, "this product has no image yet"})
		return
	}
	if s.s3 == nil {
		fail(w, apiError{http.StatusServiceUnavailable, "S3 is not configured"})
		return
	}
	obj, err := s.s3.GetObject(r.Context(), s.bucket, *key, minio.GetObjectOptions{})
	if err == nil {
		var st minio.ObjectInfo
		if st, err = obj.Stat(); err == nil {
			defer obj.Close()
			h := w.Header()
			if ctype != nil {
				h.Set("Content-Type", *ctype)
			}
			h.Set("Content-Length", strconv.FormatInt(st.Size, 10))
			h.Set("Cache-Control", "public, max-age=60")
			h.Set("ETag", st.ETag)
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
			if match := r.Header.Get("If-None-Match"); match != "" && match == st.ETag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			_, _ = io.Copy(w, obj)
			return
		}
	}
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		fail(w, apiError{http.StatusNotFound, "image missing from the bucket"})
		return
	}
	log.Printf("s3 get %s: %v", *key, err)
	fail(w, apiError{http.StatusBadGateway, "could not read the image from S3"})
}

// ---------- orders ----------

type orderItem struct {
	ProductID      *int   `json:"product_id"`
	ProductName    string `json:"product_name"`
	UnitPriceCents int    `json:"unit_price_cents"`
	Quantity       int    `json:"quantity"`
}

type order struct {
	ID              int         `json:"id"`
	CustomerName    string      `json:"customer_name"`
	CustomerEmail   string      `json:"customer_email"`
	ShippingAddress string      `json:"shipping_address"`
	Status          string      `json:"status"`
	TotalCents      int         `json:"total_cents"`
	Note            string      `json:"note"`
	ItemCount       int         `json:"item_count"`
	CreatedAt       time.Time   `json:"created_at"`
	PaidAt          *time.Time  `json:"paid_at"`
	ShippedAt       *time.Time  `json:"shipped_at"`
	UpdatedAt       time.Time   `json:"updated_at"`
	Items           []orderItem `json:"items,omitempty"`
}

const orderCols = `o.id, o.customer_name, o.customer_email, o.shipping_address, o.status, o.total_cents, o.note,
	(SELECT coalesce(sum(quantity), 0)::int FROM order_items WHERE order_id = o.id),
	o.created_at, o.paid_at, o.shipped_at, o.updated_at`

func scanOrder(row pgx.Row) (order, error) {
	var o order
	err := row.Scan(&o.ID, &o.CustomerName, &o.CustomerEmail, &o.ShippingAddress, &o.Status, &o.TotalCents, &o.Note,
		&o.ItemCount, &o.CreatedAt, &o.PaidAt, &o.ShippedAt, &o.UpdatedAt)
	return o, err
}

var orderStatuses = map[string]bool{"pending": true, "paid": true, "shipped": true, "failed": true, "cancelled": true}

func (s *server) listOrders(w http.ResponseWriter, r *http.Request) {
	limit, err := queryInt(r, "limit", 50, 1, 500)
	if err != nil {
		fail(w, err)
		return
	}
	offset, err := queryInt(r, "offset", 0, 0, 1_000_000)
	if err != nil {
		fail(w, err)
		return
	}
	args := []any{limit, offset}
	where := ""
	if st := r.URL.Query().Get("status"); st != "" {
		if !orderStatuses[st] {
			fail(w, apiError{http.StatusBadRequest, "status must be one of pending, paid, shipped, failed, cancelled"})
			return
		}
		args = append(args, st)
		where = "WHERE o.status = $3"
	}
	rows, err := s.db.Query(r.Context(), "SELECT "+orderCols+" FROM orders o "+where+" ORDER BY o.id DESC LIMIT $1 OFFSET $2", args...)
	if err != nil {
		fail(w, err)
		return
	}
	defer rows.Close()
	out := []order{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			fail(w, err)
			return
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"orders": out, "count": len(out)})
}

func (s *server) getOrder(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		fail(w, err)
		return
	}
	o, err := scanOrder(s.db.QueryRow(r.Context(), "SELECT "+orderCols+" FROM orders o WHERE o.id = $1", id))
	if err != nil {
		fail(w, err)
		return
	}
	rows, err := s.db.Query(r.Context(),
		"SELECT product_id, product_name, unit_price_cents, quantity FROM order_items WHERE order_id = $1 ORDER BY id", id)
	if err != nil {
		fail(w, err)
		return
	}
	defer rows.Close()
	o.Items = []orderItem{}
	for rows.Next() {
		var it orderItem
		if err := rows.Scan(&it.ProductID, &it.ProductName, &it.UnitPriceCents, &it.Quantity); err != nil {
			fail(w, err)
			return
		}
		o.Items = append(o.Items, it)
	}
	writeJSON(w, http.StatusOK, o)
}

// ---------- stats ----------

func (s *server) stats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	byStatus := map[string]int{"pending": 0, "paid": 0, "shipped": 0, "failed": 0, "cancelled": 0}
	rows, err := s.db.Query(ctx, "SELECT status, count(*)::int FROM orders GROUP BY status")
	if err != nil {
		fail(w, err)
		return
	}
	total := 0
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			rows.Close()
			fail(w, err)
			return
		}
		byStatus[st] = n
		total += n
	}
	rows.Close()

	var revenue, revenueToday, avgOrder int64
	err = s.db.QueryRow(ctx, `SELECT
		coalesce(sum(total_cents), 0)::bigint,
		coalesce(sum(total_cents) FILTER (WHERE created_at >= date_trunc('day', now())), 0)::bigint,
		coalesce(avg(total_cents), 0)::bigint
		FROM orders WHERE status IN ('paid', 'shipped')`).Scan(&revenue, &revenueToday, &avgOrder)
	if err != nil {
		fail(w, err)
		return
	}

	type day struct {
		Date         string `json:"date"`
		Orders       int    `json:"orders"`
		RevenueCents int64  `json:"revenue_cents"`
	}
	days := []day{}
	rows, err = s.db.Query(ctx, `SELECT to_char(d, 'YYYY-MM-DD'),
		count(o.id)::int, coalesce(sum(o.total_cents), 0)::bigint
		FROM generate_series(date_trunc('day', now()) - interval '6 days', date_trunc('day', now()), interval '1 day') d
		LEFT JOIN orders o ON o.created_at >= d AND o.created_at < d + interval '1 day' AND o.status IN ('paid', 'shipped')
		GROUP BY d ORDER BY d`)
	if err != nil {
		fail(w, err)
		return
	}
	for rows.Next() {
		var d day
		if err := rows.Scan(&d.Date, &d.Orders, &d.RevenueCents); err != nil {
			rows.Close()
			fail(w, err)
			return
		}
		days = append(days, d)
	}
	rows.Close()

	type top struct {
		ProductID    *int   `json:"product_id"`
		Name         string `json:"name"`
		Quantity     int    `json:"quantity"`
		RevenueCents int64  `json:"revenue_cents"`
	}
	tops := []top{}
	rows, err = s.db.Query(ctx, `SELECT i.product_id, max(i.product_name), sum(i.quantity)::int, sum(i.quantity * i.unit_price_cents)::bigint
		FROM order_items i JOIN orders o ON o.id = i.order_id WHERE o.status IN ('paid', 'shipped')
		GROUP BY i.product_id ORDER BY 3 DESC, 4 DESC LIMIT 5`)
	if err != nil {
		fail(w, err)
		return
	}
	for rows.Next() {
		var t top
		if err := rows.Scan(&t.ProductID, &t.Name, &t.Quantity, &t.RevenueCents); err != nil {
			rows.Close()
			fail(w, err)
			return
		}
		tops = append(tops, t)
	}
	rows.Close()

	var products, lowStock int
	if err := s.db.QueryRow(ctx, "SELECT count(*)::int, count(*) FILTER (WHERE stock < 5)::int FROM products").Scan(&products, &lowStock); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"revenue_cents":       revenue,
		"revenue_today_cents": revenueToday,
		"average_order_cents": avgOrder,
		"orders_total":        total,
		"orders_by_status":    byStatus,
		"last_7_days":         days,
		"top_products":        tops,
		"products":            products,
		"low_stock_products":  lowStock,
		"note":                "revenue counts paid and shipped orders",
	})
}
