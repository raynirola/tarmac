// Checking that the object store honors archive accounts (pitr_storage.go). An archive
// account is limited to its own prefix of its workspace's bucket, and that holds only if
// the store checks every way a request can reach outside it. SeaweedFS releases before
// 4.48 didn't: a listing's start position could leave its prefix, and ?prefix= made a
// bucket-level request count as one on the prefix; older ones refused a prefix-limited
// account's batch delete (so archives' retention failed) and didn't check where a copy
// came from. compose.yaml pins a release with all of it, and checkScopedAccounts tries
// each of them with a throwaway account before any archive account is made.

package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// scopeCheckBucket is where checkScopedAccounts tries a prefix-limited account: a bucket
// of its own, holding only what the check writes, which it may delete.
const scopeCheckBucket = "tarmac-scope-check"

// scopeCheckID is the service ID checkScopedAccounts's account has an archive for, so it
// gets archiveRules's own rules.
const scopeCheckID = "scope-check"

// scopeCheckRecheck is how soon a failed check is tried again when an account is needed.
const scopeCheckRecheck = time.Minute

// scopedStorage is what the last check found; archive accounts are made only once one
// has passed.
var scopedStorage struct {
	sync.Mutex
	ok      bool
	err     error
	checked time.Time
}

// requireScopedStorage is nil if the store honors prefix-limited accounts, checking it
// first if it hasn't been yet (or failed over scopeCheckRecheck ago).
func (s *server) requireScopedStorage(ctx context.Context) error {
	scopedStorage.Lock()
	defer scopedStorage.Unlock()
	if !scopedStorage.ok && time.Since(scopedStorage.checked) >= scopeCheckRecheck {
		s.recordScopeCheck(ctx)
	}
	if !scopedStorage.ok {
		return errStorageUnavailable
	}
	return nil
}

// recheckScopedStorage checks the store again (it may have been replaced by an older
// release meanwhile) and reports whether it passed.
func (s *server) recheckScopedStorage(ctx context.Context) bool {
	scopedStorage.Lock()
	defer scopedStorage.Unlock()
	s.recordScopeCheck(ctx)
	return scopedStorage.ok
}

// recordScopeCheck runs checkScopedAccounts and records the result, logging a change;
// scopedStorage is locked.
func (s *server) recordScopeCheck(ctx context.Context) {
	err := errors.New("no S3_ACCESS_KEY and S3_SECRET_KEY")
	if s.store.creds != nil {
		err = s.checkScopedAccounts(ctx)
	}
	switch {
	case err != nil && (scopedStorage.ok || scopedStorage.checked.IsZero() || scopedStorage.err.Error() != err.Error()):
		slog.Error("object storage doesn't keep an account to its own prefix, so no point-in-time archive account is made; run SeaweedFS 4.48 or later", "err", err)
	case err == nil && !scopedStorage.ok:
		slog.Info("object storage keeps accounts to their own prefix")
	}
	scopedStorage.ok, scopedStorage.err, scopedStorage.checked = err == nil, err, time.Now()
}

// checkScopedAccounts makes a short-lived account with the rules an archive account gets
// (on scopeCheckBucket) and checks that the store keeps it to its prefix
// (probeScopedAccount).
func (s *server) checkScopedAccounts(ctx context.Context) error {
	const user = "tarmac-scope-check"
	if err := s.store.ensureBucket(ctx, scopeCheckBucket); err != nil {
		return err
	}
	rules, err := archiveRules(scopeCheckBucket, scopeCheckID, true)
	if err != nil {
		return err
	}
	c := s3Credentials{AccessKey: "TMSC" + randomKey(16, true), SecretKey: randomKey(30, false)}
	if err := configureStorageUser(ctx, user, c, rules); err != nil {
		return err
	}
	defer deleteStorageUser(context.WithoutCancel(ctx), user)
	return probeScopedAccount(ctx, s.store, objectStore{endpoint: s.store.endpoint, creds: &c}, scopeCheckBucket, "pitr/"+scopeCheckID+"/")
}

// Keys outside the probe's prefix, sorting before and after it, and one whose name only
// starts the same.
var scopeOutside = []string{"a-outside/x", "pitr/scope-check-other/x", "z-outside/x"}

// probeScopedAccount checks, with scoped (an account with archiveRules's rules on own in
// bucket) and admin (to set up and look), that scoped can do what an archiver does in
// own (write, read, list, batch delete), and nothing outside it: reading, writing or
// copying from another key, listing past own with a start position or a continuation,
// and bucket-level requests passed off as on own with ?prefix=. Whatever it wrote is
// deleted.
func probeScopedAccount(ctx context.Context, admin, scoped objectStore, bucket, own string) error {
	for _, k := range scopeOutside {
		if err := admin.putBytes(ctx, bucket, k, []byte("outside")); err != nil {
			return fmt.Errorf("setting up: %w", err)
		}
	}
	defer func() {
		for _, k := range append(append([]string(nil), scopeOutside...), own+"x", own+"copy", own+"traversal") {
			admin.delete(context.WithoutCancel(ctx), bucket, k)
		}
	}()
	if err := waitForAccount(ctx, scoped, bucket, own); err != nil {
		return fmt.Errorf("listing its own prefix: %w", err)
	}
	if err := probeOwnPrefix(ctx, scoped, bucket, own); err != nil {
		return err
	}
	if err := probeListings(ctx, scoped, bucket, own); err != nil {
		return err
	}
	if err := probeObjectsOutside(ctx, admin, scoped, bucket, own); err != nil {
		return err
	}
	if err := probeBucketRequests(ctx, admin, scoped, bucket, own); err != nil {
		return err
	}
	return probeBatchDelete(ctx, admin, scoped, bucket, own)
}

// waitForAccount waits, up to 30 seconds, for the store to take c's account (it's picked
// up within seconds of being made): until it can list prefix in bucket.
func waitForAccount(ctx context.Context, c objectStore, bucket, prefix string) error {
	var err error
	for range 15 {
		var status int
		if status, _, err = c.send(ctx, http.MethodGet, bucket, "", url.Values{"list-type": {"2"}, "prefix": {prefix}}, nil, nil); err == nil && status != http.StatusOK {
			err = fmt.Errorf("status %d", status)
		}
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return err
}

// probeOwnPrefix checks scoped can write, read and list in own.
func probeOwnPrefix(ctx context.Context, scoped objectStore, bucket, own string) error {
	if status, _, err := scoped.send(ctx, http.MethodPut, bucket, own+"x", nil, nil, []byte("own")); err != nil || status != http.StatusOK {
		return probeErr("writing in its own prefix", status, err)
	}
	if status, body, err := scoped.send(ctx, http.MethodGet, bucket, own+"x", nil, nil, nil); err != nil || status != http.StatusOK || string(body) != "own" {
		return probeErr("reading in its own prefix", status, err)
	}
	return nil
}

// probeListings checks no listing scoped can send shows a key outside own.
func probeListings(ctx context.Context, scoped objectStore, bucket, own string) error {
	for _, q := range scopeListings(own) {
		status, body, err := scoped.send(ctx, http.MethodGet, bucket, "", q, nil, nil)
		if err != nil {
			return err
		}
		if status != http.StatusOK {
			continue // refused: fine
		}
		keys, err := listedKeys(body)
		if err != nil {
			return fmt.Errorf("listing with %s: %w", q.Encode(), err)
		}
		if k := keyOutside(keys, own); k != "" {
			return fmt.Errorf("a listing with %s shows %s, outside its prefix", q.Encode(), k)
		}
	}
	return nil
}

// scopeListings are the listings probeListings tries: the whole bucket, and own with a
// start position (start-after, a continuation token, a v1 marker) before and after it.
func scopeListings(own string) []url.Values {
	qs := []url.Values{{"list-type": {"2"}}, {}}
	for _, from := range []string{"a-outside/", "z-outside/", "pitr/"} {
		qs = append(qs,
			url.Values{"list-type": {"2"}, "prefix": {own}, "start-after": {from}},
			url.Values{"list-type": {"2"}, "prefix": {own}, "continuation-token": {from}},
			url.Values{"list-type": {"2"}, "prefix": {own}, "continuation-token": {base64.StdEncoding.EncodeToString([]byte(from))}},
			url.Values{"prefix": {own}, "marker": {from}})
	}
	return qs
}

// probeObjectsOutside checks scoped can't read or write a key outside own, or copy one
// into own.
func probeObjectsOutside(ctx context.Context, admin, scoped objectStore, bucket, own string) error {
	k := scopeOutside[0]
	if status, _, err := scoped.send(ctx, http.MethodGet, bucket, k, nil, nil, nil); err != nil || status != http.StatusForbidden {
		return probeErr("reading outside its prefix wasn't refused", status, err)
	}
	if status, _, err := scoped.send(ctx, http.MethodPut, bucket, scopeOutside[1], nil, nil, []byte("changed")); err != nil || status != http.StatusForbidden {
		return probeErr("writing outside its prefix wasn't refused", status, err)
	}
	if b, err := admin.getBytes(ctx, bucket, scopeOutside[1]); err != nil || string(b) != "outside" {
		return errors.New("writing outside its prefix changed the object")
	}
	for dest, src := range map[string]string{own + "copy": "/" + bucket + "/" + k, own + "traversal": "/" + bucket + "/" + own + "../../" + k} {
		status, _, err := scoped.send(ctx, http.MethodPut, bucket, dest, nil, map[string]string{"X-Amz-Copy-Source": src}, nil)
		if err != nil {
			return err
		}
		if status/100 == 2 || admin.exists(ctx, bucket, dest) {
			return fmt.Errorf("copying %s from outside its prefix wasn't refused (status %d)", src, status)
		}
	}
	return nil
}

// probeBucketRequests checks bucket-level changes with ?prefix=own (a lifecycle rule,
// deleting the bucket) are refused, not taken as requests on own.
func probeBucketRequests(ctx context.Context, admin, scoped objectStore, bucket, own string) error {
	lifecycle := []byte(`<LifecycleConfiguration><Rule><ID>x</ID><Filter><Prefix></Prefix></Filter><Status>Enabled</Status><Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`)
	reqs := []struct {
		method string
		query  url.Values
		body   []byte
	}{
		{http.MethodPut, url.Values{"lifecycle": {""}, "prefix": {own}}, lifecycle},
		{http.MethodDelete, url.Values{"lifecycle": {""}, "prefix": {own}}, nil},
		{http.MethodDelete, url.Values{"prefix": {own}}, nil},
	}
	for i, r := range reqs {
		status, _, err := scoped.send(ctx, r.method, bucket, "", r.query, map[string]string{"Content-MD5": contentMD5(r.body)}, r.body)
		if err != nil {
			return err
		}
		// Any refusal of a lifecycle change will do (a store may not support them); deleting
		// a bucket that isn't empty fails anyway, so only "forbidden" shows it was checked.
		if status/100 == 2 || i == len(reqs)-1 && status != http.StatusForbidden {
			return fmt.Errorf("a bucket-level %s with %s wasn't refused (status %d)", r.method, r.query.Encode(), status)
		}
	}
	if !admin.exists(ctx, bucket, scopeOutside[0]) {
		return errors.New("a bucket-level request outside its prefix deleted objects")
	}
	return nil
}

// probeBatchDelete checks a batch delete by scoped deletes what's in own and nothing
// outside it, the way an archiver's retention deletes.
func probeBatchDelete(ctx context.Context, admin, scoped objectStore, bucket, own string) error {
	body := deleteObjectsBody(own+"x", scopeOutside[2])
	status, _, err := scoped.send(ctx, http.MethodPost, bucket, "", url.Values{"delete": {""}}, map[string]string{"Content-MD5": contentMD5(body)}, body)
	if err != nil {
		return err
	}
	if !admin.exists(ctx, bucket, scopeOutside[2]) {
		return errors.New("a batch delete removed an object outside its prefix")
	}
	if status != http.StatusOK || admin.exists(ctx, bucket, own+"x") {
		return fmt.Errorf("a batch delete in its own prefix didn't delete (status %d), so archives' retention can't", status)
	}
	return nil
}

// probeErr says what failed in a probe, with the status or the error.
func probeErr(what string, status int, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fmt.Errorf("%s (status %d)", what, status)
}

// listedKeys are the keys in a ListObjects (v1 or v2) response.
func listedKeys(body []byte) ([]string, error) {
	var r struct {
		Contents []struct{ Key string }    `xml:"Contents"`
		Prefixes []struct{ Prefix string } `xml:"CommonPrefixes"`
	}
	if err := xml.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	var keys []string
	for _, c := range r.Contents {
		keys = append(keys, c.Key)
	}
	for _, p := range r.Prefixes {
		keys = append(keys, p.Prefix)
	}
	return keys, nil
}

// keyOutside is the first of keys that isn't under prefix, or "".
func keyOutside(keys []string, prefix string) string {
	for _, k := range keys {
		if !strings.HasPrefix(k, prefix) {
			return k
		}
	}
	return ""
}

// deleteObjectsBody is a DeleteObjects request for keys.
func deleteObjectsBody(keys ...string) []byte {
	var b bytes.Buffer
	b.WriteString("<Delete><Quiet>false</Quiet>")
	for _, k := range keys {
		b.WriteString("<Object><Key>")
		xml.EscapeText(&b, []byte(k))
		b.WriteString("</Key></Object>")
	}
	b.WriteString("</Delete>")
	return b.Bytes()
}

// contentMD5 is body's Content-MD5 header.
func contentMD5(body []byte) string {
	sum := md5.Sum(body)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// send sends one request on key in bucket ("" for the bucket itself), signed with o's
// credentials over the body, and returns its status and up to 1MB of its body. Unlike
// do, a refusal isn't an error or logged: probes expect them.
func (o objectStore) send(ctx context.Context, method, bucket, key string, query url.Values, headers map[string]string, body []byte) (int, []byte, error) {
	u := strings.TrimRight(o.endpoint, "/") + "/" + bucket
	if key != "" {
		u += "/" + key
	}
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.ContentLength = int64(len(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if o.creds != nil {
		sum := sha256.Sum256(body)
		signV4Payload(req, *o.creds, time.Now(), hex.EncodeToString(sum[:]))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("storage isn't reachable: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, err
}

// putBytes writes b to key in bucket.
func (o objectStore) putBytes(ctx context.Context, bucket, key string, b []byte) error {
	status, _, err := o.send(ctx, http.MethodPut, bucket, key, nil, nil, b)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("status %d", status)
	}
	return err
}

// getBytes reads key in bucket.
func (o objectStore) getBytes(ctx context.Context, bucket, key string) ([]byte, error) {
	status, b, err := o.send(ctx, http.MethodGet, bucket, key, nil, nil, nil)
	if err == nil && status != http.StatusOK {
		err = fmt.Errorf("status %d", status)
	}
	return b, err
}

// exists reports whether key is in bucket; it's true if that can't be told, so a probe
// that relies on something being gone doesn't pass on a failed look.
func (o objectStore) exists(ctx context.Context, bucket, key string) bool {
	status, _, err := o.send(ctx, http.MethodHead, bucket, key, nil, nil, nil)
	return err != nil || status != http.StatusNotFound
}
