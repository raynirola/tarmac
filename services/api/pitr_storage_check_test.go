package main

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStore is an S3 store with two accounts, admin and scoped (with rules), that checks
// requests the way a store that honors prefix-limited accounts does, unless one of its
// flaws (the ones older SeaweedFS releases had, and others a store could have) is set.
type fakeStore struct {
	mu      sync.Mutex
	objects map[string][]byte // bucket/key
	uploads map[string]string // upload ID → bucket/key
	rules   []string

	listLeaks          bool // a listing's start position takes it out of its prefix
	promotePrefix      bool // a bucket-level request with ?prefix= counts as one on the prefix
	noBatchDelete      bool // a batch delete needs bucket-wide access
	copyUnchecked      bool // a copy's source isn't checked
	listUnscoped       bool // a listing's prefix isn't checked
	listUnderParent    bool // a listing of a prefix any rule is under is allowed, whole
	deleteUnchecked    bool // a single-object delete isn't checked
	copyDestUnchecked  bool // a copy checks only its source
	multipartUnchecked bool // parts are checked against the upload's own key, not the request's
	presignUnchecked   bool // a presigned request isn't held to its account's rules
	wrongCode          bool // refusals say SignatureDoesNotMatch, not AccessDenied
	lyingBatch         bool // a batch delete reports keys it refused as deleted
}

var credentialKey = regexp.MustCompile(`Credential=([A-Z0-9]+)/`)

// account is who signed r: from its Authorization header, or a presigned query.
func (f *fakeStore) account(r *http.Request) string {
	if m := credentialKey.FindStringSubmatch(r.Header.Get("Authorization")); m != nil {
		return m[1]
	}
	if c, _, ok := strings.Cut(r.URL.Query().Get("X-Amz-Credential"), "/"); ok && r.URL.Query().Get("X-Amz-Signature") != "" {
		if f.presignUnchecked {
			return "ADMIN"
		}
		return c
	}
	return ""
}

func (f *fakeStore) allowed(r *http.Request, action, bucket, key string) bool {
	a := f.account(r)
	return a == "ADMIN" || a == "SCOPED" && allows(f.rules, action, bucket, key)
}

// deny refuses a request as the store does.
func (f *fakeStore) deny(w http.ResponseWriter) {
	w.WriteHeader(http.StatusForbidden)
	code := "AccessDenied"
	if f.wrongCode {
		code = "SignatureDoesNotMatch"
	}
	io.WriteString(w, "<Error><Code>"+code+"</Code><Message>no</Message></Error>")
}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if key == "" {
		f.serveBucket(w, r, bucket)
		return
	}
	q := r.URL.Query()
	if q.Has("uploads") || q.Has("uploadId") {
		f.serveMultipart(w, r, bucket, key)
		return
	}
	full := bucket + "/" + key
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !f.allowed(r, "Read", bucket, key) {
			f.deny(w)
		} else if b, ok := f.objects[full]; !ok {
			w.WriteHeader(http.StatusNotFound)
		} else {
			w.Write(b)
		}
	case http.MethodPut:
		src := r.Header.Get("X-Amz-Copy-Source")
		if !(src != "" && f.copyDestUnchecked) && !f.allowed(r, "Write", bucket, key) {
			f.deny(w)
			return
		}
		if src != "" {
			b, ok := f.copySource(w, r, src)
			if ok {
				f.objects[full] = b
			}
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.objects[full] = b
	case http.MethodDelete:
		if !f.deleteUnchecked && !f.allowed(r, "Write", bucket, key) {
			f.deny(w)
			return
		}
		delete(f.objects, full)
		w.WriteHeader(http.StatusNoContent)
	}
}

// copySource is a copy's source object, if r may read it; if not, it answers r.
func (f *fakeStore) copySource(w http.ResponseWriter, r *http.Request, src string) ([]byte, bool) {
	src = path.Clean("/" + src)[1:]
	sb, sk, _ := strings.Cut(src, "/")
	if !f.copyUnchecked && !f.allowed(r, "Read", sb, sk) {
		f.deny(w)
		return nil, false
	}
	b, ok := f.objects[src]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
	}
	return b, ok
}

func (f *fakeStore) serveMultipart(w http.ResponseWriter, r *http.Request, bucket, key string) {
	q := r.URL.Query()
	target := key
	if id := q.Get("uploadId"); id != "" {
		up, ok := f.uploads[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, "<Error><Code>NoSuchUpload</Code></Error>")
			return
		}
		if f.multipartUnchecked {
			_, target, _ = strings.Cut(up, "/")
		}
	}
	if !f.allowed(r, "Write", bucket, target) {
		f.deny(w)
		return
	}
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		id := "up" + strings.Repeat("x", len(f.uploads)+1)
		f.uploads[id] = bucket + "/" + key
		io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>"+id+"</UploadId></InitiateMultipartUploadResult>")
	case r.Method == http.MethodPut:
		if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
			if _, ok := f.copySource(w, r, src); !ok {
				return
			}
		}
		w.Header().Set("ETag", `"x"`)
	case r.Method == http.MethodPost:
		f.objects[bucket+"/"+key] = []byte("parts")
		delete(f.uploads, q.Get("uploadId"))
		io.WriteString(w, "<CompleteMultipartUploadResult/>")
	case r.Method == http.MethodDelete:
		delete(f.uploads, q.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeStore) serveBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	switch {
	case r.Method == http.MethodGet:
		underParent := f.listUnderParent && prefix != "" && slices.ContainsFunc(f.rules, func(rule string) bool {
			return strings.HasPrefix(rule, "List:"+bucket+"/"+prefix)
		})
		if !f.listUnscoped && !underParent && !f.allowed(r, "List", bucket, prefix) {
			f.deny(w)
			return
		}
		f.list(w, bucket, prefix, q.Get("start-after")+q.Get("continuation-token")+q.Get("marker"))
	case r.Method == http.MethodPost && q.Has("delete"):
		f.batchDelete(w, r, bucket)
	default: // a bucket-level change: a lifecycle rule, deleting the bucket
		target := ""
		if f.promotePrefix {
			target = prefix
		}
		if !f.allowed(r, "Write", bucket, target) {
			f.deny(w)
			return
		}
		if r.Method == http.MethodDelete && !q.Has("lifecycle") {
			for k := range f.objects {
				if strings.HasPrefix(k, bucket+"/") {
					w.WriteHeader(http.StatusConflict)
					io.WriteString(w, "<Error><Code>BucketNotEmpty</Code></Error>")
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}
}

func (f *fakeStore) list(w http.ResponseWriter, bucket, prefix, from string) {
	var keys []string
	for k := range f.objects {
		k = strings.TrimPrefix(k, bucket+"/")
		inPrefix := strings.HasPrefix(k, prefix) || f.listLeaks && from != ""
		if inPrefix && k > from {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("<ListBucketResult>")
	for _, k := range keys {
		b.WriteString("<Contents><Key>" + k + "</Key></Contents>")
	}
	b.WriteString("</ListBucketResult>")
	io.WriteString(w, b.String())
}

func (f *fakeStore) batchDelete(w http.ResponseWriter, r *http.Request, bucket string) {
	if f.noBatchDelete && !f.allowed(r, "Write", bucket, "") {
		f.deny(w)
		return
	}
	var req struct {
		Objects []struct{ Key string } `xml:"Object"`
	}
	body, _ := io.ReadAll(r.Body)
	if xml.Unmarshal(body, &req) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var b strings.Builder
	b.WriteString("<DeleteResult>")
	for _, o := range req.Objects {
		if f.allowed(r, "Write", bucket, o.Key) {
			delete(f.objects, bucket+"/"+o.Key)
		} else if !f.lyingBatch {
			b.WriteString("<Error><Key>" + o.Key + "</Key><Code>AccessDenied</Code></Error>")
			continue
		}
		b.WriteString("<Deleted><Key>" + o.Key + "</Key></Deleted>")
	}
	b.WriteString("</DeleteResult>")
	io.WriteString(w, b.String())
}

// probeFake runs probeScopedAccount against f with archiveRules's rules.
func probeFake(t *testing.T, f *fakeStore) error {
	t.Helper()
	rules, err := archiveRules(scopeCheckBucket, scopeCheckID, true)
	if err != nil {
		t.Fatal(err)
	}
	f.objects, f.uploads, f.rules = map[string][]byte{}, map[string]string{}, rules
	srv := httptest.NewServer(f)
	defer srv.Close()
	admin := objectStore{endpoint: srv.URL, creds: &s3Credentials{AccessKey: "ADMIN", SecretKey: "x"}}
	scoped := objectStore{endpoint: srv.URL, creds: &s3Credentials{AccessKey: "SCOPED", SecretKey: "y"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = probeScopedAccount(ctx, admin, scoped, scopeCheckBucket, "pitr/"+scopeCheckID+"/")
	if len(f.objects) != 0 {
		t.Errorf("the probe left objects behind: %v", f.objects)
	}
	if err == nil && len(f.uploads) != 0 {
		t.Errorf("the probe left uploads behind: %v", f.uploads)
	}
	return err
}

func TestProbePassesAStoreThatKeepsAccountsToTheirPrefix(t *testing.T) {
	if err := probeFake(t, &fakeStore{}); err != nil {
		t.Fatal(err)
	}
}

func TestProbeFailsEachKnownFlaw(t *testing.T) {
	for want, f := range map[string]*fakeStore{
		"start-after":                       {listLeaks: true},
		"bucket-level":                      {promotePrefix: true},
		"batch delete in its own":           {noBatchDelete: true},
		"copying from outside":              {copyUnchecked: true},
		"shows a-outside/x":                 {listUnscoped: true},
		"listing with prefix=pitr%2F shows": {listUnderParent: true},
		"deleting outside":                  {deleteUnchecked: true},
		"copying from its prefix to":        {copyDestUnchecked: true},
		"part of a key outside":             {multipartUnchecked: true},
		"presigned read outside":            {presignUnchecked: true},
		"AccessDenied":                      {wrongCode: true},
		"says it deleted":                   {lyingBatch: true},
	} {
		if err := probeFake(t, f); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a store with the flaw %q: the probe says %v", want, err)
		}
	}
}

func TestScopeListingsTryEveryPrefixAndStartPosition(t *testing.T) {
	own := "pitr/x/"
	var starts, prefixes []string
	for _, l := range scopeListings(own) {
		for _, p := range []string{"start-after", "continuation-token", "marker"} {
			if l.query.Has(p) {
				starts = append(starts, p)
				if l.query.Get("prefix") != own || !l.fromOwn {
					t.Errorf("%s without the account's prefix: %v", p, l.query)
				}
			}
		}
		if !l.fromOwn {
			prefixes = append(prefixes, l.query.Get("prefix"))
		}
	}
	for _, p := range []string{"start-after", "continuation-token", "marker"} {
		if !slices.Contains(starts, p) {
			t.Errorf("no listing with %s", p)
		}
	}
	for _, p := range []string{"", "pitr/", "pitr/x", "pitr/x-other/"} {
		if !slices.Contains(prefixes, p) {
			t.Errorf("no listing with the prefix %q: %v", p, prefixes)
		}
	}
}

// TestPresignV4 signs as AWS's documented example does (GET /test.txt, the
// examplebucket's).
func TestPresignV4(t *testing.T) {
	u, _ := url.Parse("https://examplebucket.s3.amazonaws.com/test.txt")
	c := s3Credentials{AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	presignV4(http.MethodGet, u, c, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC), 24*time.Hour)
	if got := u.Query().Get("X-Amz-Signature"); got != "aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404" {
		t.Errorf("signature %s, query %s", got, u.RawQuery)
	}
}

func TestErrorCodeIn(t *testing.T) {
	if c := errorCodeIn([]byte(`<?xml version="1.0"?><Error><Code>AccessDenied</Code><Message>x</Message></Error>`)); c != "AccessDenied" {
		t.Errorf("code %q", c)
	}
	for _, body := range []string{"", "Forbidden", "<ListBucketResult><Code>AccessDenied</Code></ListBucketResult>"} {
		if c := errorCodeIn([]byte(body)); c != "" {
			t.Errorf("%q: code %q", body, c)
		}
	}
}

func TestListedKeys(t *testing.T) {
	keys, err := listedKeys([]byte(`<ListBucketResult><Contents><Key>pitr/a/x</Key></Contents><CommonPrefixes><Prefix>other/</Prefix></CommonPrefixes></ListBucketResult>`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"pitr/a/x", "other/"}) {
		t.Errorf("keys: %v", keys)
	}
	if k := keyOutside(keys, "pitr/a/"); k != "other/" {
		t.Errorf("keyOutside: %q", k)
	}
	if k := keyOutside(keys[:1], "pitr/a/"); k != "" {
		t.Errorf("keyOutside of keys inside: %q", k)
	}
	if _, err := listedKeys([]byte("not xml <")); err == nil {
		t.Error("a broken listing accepted")
	}
}

func TestDeleteObjectsBodyEscapesKeys(t *testing.T) {
	b := string(deleteObjectsBody("a&b", "<c>"))
	if !strings.Contains(b, "<Key>a&amp;b</Key>") || !strings.Contains(b, "<Key>&lt;c&gt;</Key>") {
		t.Errorf("body: %s", b)
	}
	if contentMD5(nil) != "1B2M2Y8AsgTpgAmY7PhCfg==" {
		t.Errorf("Content-MD5 of nothing: %s", contentMD5(nil))
	}
}

func TestSharedKeyDue(t *testing.T) {
	now := time.Now()
	recent, old := now.Add(-time.Hour), now.Add(-100*time.Hour)
	cases := []struct {
		pending         bool
		since           *time.Time
		retire, overdue bool
	}{
		{false, nil, true, false},
		{false, &old, true, false},
		{true, nil, false, false},
		{true, &recent, false, false},
		{true, &old, true, true},
	}
	for _, c := range cases {
		retire, overdue := sharedKeyDue(c.pending, c.since, now, 72*time.Hour)
		if retire != c.retire || overdue != c.overdue {
			t.Errorf("sharedKeyDue(%v, %v) = %v, %v", c.pending, c.since, retire, overdue)
		}
	}
	t.Setenv("PITR_SHARED_KEY_GRACE", "")
	if sharedKeyGrace() != 72*time.Hour {
		t.Errorf("default grace: %s", sharedKeyGrace())
	}
	t.Setenv("PITR_SHARED_KEY_GRACE", "6h")
	if sharedKeyGrace() != 6*time.Hour {
		t.Errorf("grace: %s", sharedKeyGrace())
	}
}
