// The platform's own object storage (the S3 service from compose.yaml) holds source
// archives, so deployments can be rebuilt and promoted, database backups, and (in each
// workspace's own bucket) point-in-time archives. Requests are signed (SigV4) with the
// platform's credentials when S3_ACCESS_KEY is set (storage_accounts.go).

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// The platform's own buckets.
const (
	sourcesBucket = "tarmac-sources"
	backupsBucket = "tarmac-backups"
)

// objectStore is an S3-compatible store reached over HTTP.
type objectStore struct {
	endpoint string
	creds    *s3Credentials // nil: unsigned requests (an anonymous store)
}

// url is the path-style URL of key in bucket.
func (o objectStore) url(bucket, key string) string {
	return strings.TrimRight(o.endpoint, "/") + "/" + bucket + "/" + key
}

// do sends one request, signed when the store has credentials; size, if not negative,
// is the body's length. A response that isn't a success is an error carrying the
// store's message; otherwise the caller closes the body.
func (o objectStore) do(ctx context.Context, method, url string, body io.Reader, size int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	if o.creds != nil {
		signV4(req, *o.creds, time.Now())
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		slog.Warn("object storage unreachable", "method", method, "url", url, "err", err)
		return nil, fmt.Errorf("storage isn't reachable right now; try again in a few minutes")
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusConflict {
			slog.Warn("object storage request failed", "method", method, "url", url, "status", resp.Status, "body", string(bytes.TrimSpace(msg)))
		}
		// The store's error code (e.g. BucketAlreadyExists) stays in the message, for
		// callers that look for it; its URL, bucket and key don't.
		code := ""
		if m := s3ErrorCode.FindSubmatch(msg); m != nil {
			code = " " + string(m[1])
		}
		return nil, fmt.Errorf("storage request failed: %s%s", resp.Status, code)
	}
	return resp, nil
}

// s3ErrorCode finds the code in an S3 error response, e.g. NoSuchKey.
var s3ErrorCode = regexp.MustCompile(`<Code>([A-Za-z]+)</Code>`)

// ensureBuckets creates the platform's buckets if they don't exist.
func (o objectStore) ensureBuckets(ctx context.Context) error {
	for _, b := range []string{sourcesBucket, backupsBucket} {
		if err := o.ensureBucket(ctx, b); err != nil {
			return err
		}
	}
	return nil
}

// ensureBucket creates bucket unless it exists.
func (o objectStore) ensureBucket(ctx context.Context, bucket string) error {
	resp, err := o.do(ctx, http.MethodPut, strings.TrimRight(o.endpoint, "/")+"/"+bucket, nil, 0)
	if err != nil && !strings.Contains(err.Error(), "BucketAlreadyExists") && !strings.Contains(err.Error(), "BucketAlreadyOwnedByYou") {
		return err
	}
	if resp != nil {
		resp.Body.Close()
	}
	return nil
}

// putFile uploads a local file.
func (o objectStore) putFile(ctx context.Context, bucket, key, path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	resp, err := o.do(ctx, http.MethodPut, o.url(bucket, key), f, info.Size())
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return info.Size(), nil
}

// get opens an object for reading; the caller closes it.
func (o objectStore) get(ctx context.Context, bucket, key string) (io.ReadCloser, error) {
	resp, err := o.do(ctx, http.MethodGet, o.url(bucket, key), nil, -1)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// delete removes key from bucket.
func (o objectStore) delete(ctx context.Context, bucket, key string) error {
	resp, err := o.do(ctx, http.MethodDelete, o.url(bucket, key), nil, 0)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}
