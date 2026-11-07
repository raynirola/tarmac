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
// flaws (the ones older SeaweedFS releases had) is set.
type fakeStore struct {
	mu      sync.Mutex
	objects map[string][]byte // bucket/key
	rules   []string

	listLeaks     bool // a listing's start position takes it out of its prefix
	promotePrefix bool // a bucket-level request with ?prefix= counts as one on the prefix
	noBatchDelete bool // a batch delete needs bucket-wide access
	copyUnchecked bool // a copy's source isn't checked
	listUnscoped  bool // a listing's prefix isn't checked
}

var credentialKey = regexp.MustCompile(`Credential=([A-Z0-9]+)/`)

func (f *fakeStore) allowed(r *http.Request, action, bucket, key string) bool {
	m := credentialKey.FindStringSubmatch(r.Header.Get("Authorization"))
	if m == nil {
		return false
	}
	return m[1] == "ADMIN" || m[1] == "SCOPED" && allows(f.rules, action, bucket, key)
}

func (f *fakeStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if key == "" {
		f.serveBucket(w, r, bucket)
		return
	}
	full := bucket + "/" + key
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !f.allowed(r, "Read", bucket, key) {
			w.WriteHeader(http.StatusForbidden)
		} else if b, ok := f.objects[full]; !ok {
			w.WriteHeader(http.StatusNotFound)
		} else {
			w.Write(b)
		}
	case http.MethodPut:
		if !f.allowed(r, "Write", bucket, key) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
			src = path.Clean("/" + src)[1:]
			sb, sk, _ := strings.Cut(src, "/")
			if !f.copyUnchecked && !f.allowed(r, "Read", sb, sk) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			b, ok := f.objects[src]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			f.objects[full] = b
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.objects[full] = b
	case http.MethodDelete:
		if !f.allowed(r, "Write", bucket, key) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		delete(f.objects, full)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (f *fakeStore) serveBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	switch {
	case r.Method == http.MethodGet:
		if !f.listUnscoped && !f.allowed(r, "List", bucket, prefix) {
			w.WriteHeader(http.StatusForbidden)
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
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method == http.MethodDelete && !q.Has("lifecycle") {
			for k := range f.objects {
				if strings.HasPrefix(k, bucket+"/") {
					w.WriteHeader(http.StatusConflict)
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
		w.WriteHeader(http.StatusForbidden)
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
	for _, o := range req.Objects {
		if f.allowed(r, "Write", bucket, o.Key) {
			delete(f.objects, bucket+"/"+o.Key)
		}
	}
	io.WriteString(w, "<DeleteResult/>")
}

// probeFake runs probeScopedAccount against f with archiveRules's rules.
func probeFake(t *testing.T, f *fakeStore) error {
	t.Helper()
	rules, err := archiveRules(scopeCheckBucket, scopeCheckID, true)
	if err != nil {
		t.Fatal(err)
	}
	f.objects, f.rules = map[string][]byte{}, rules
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
	return err
}

func TestProbePassesAStoreThatKeepsAccountsToTheirPrefix(t *testing.T) {
	if err := probeFake(t, &fakeStore{}); err != nil {
		t.Fatal(err)
	}
}

func TestProbeFailsEachKnownFlaw(t *testing.T) {
	for want, f := range map[string]*fakeStore{
		"start-after":  {listLeaks: true},
		"bucket-level": {promotePrefix: true},
		"batch delete": {noBatchDelete: true},
		"copying":      {copyUnchecked: true},
		"listing with": {listUnscoped: true},
	} {
		if err := probeFake(t, f); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a store with the flaw %q: the probe says %v", want, err)
		}
	}
}

func TestScopeListingsTryEveryStartPosition(t *testing.T) {
	var starts []string
	for _, q := range scopeListings("pitr/x/") {
		for _, p := range []string{"start-after", "continuation-token", "marker"} {
			if q.Has(p) {
				starts = append(starts, p)
				if q.Get("prefix") != "pitr/x/" {
					t.Errorf("%s without the account's prefix: %v", p, q)
				}
			}
		}
	}
	for _, p := range []string{"start-after", "continuation-token", "marker"} {
		if !slices.Contains(starts, p) {
			t.Errorf("no listing with %s", p)
		}
	}
	if !slices.ContainsFunc(scopeListings("pitr/x/"), func(q url.Values) bool { return !q.Has("prefix") }) {
		t.Error("no listing of the whole bucket")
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
