// Checking that the object store honors archive accounts (pitr_storage.go). An archive
// account is limited to its own prefix of its workspace's bucket, and that holds only if
// the store checks every way a request can reach outside it. SeaweedFS releases before
// 4.48 didn't: a listing's start position could leave its prefix, and ?prefix= made a
// bucket-level request count as one on the prefix; older ones refused a prefix-limited
// account's batch delete (so archives' retention failed) and didn't check where a copy
// came from. compose.yaml pins a release with all of it, and checkScopedAccounts tries
// each of them, and every other way out it can think of (probeScopedAccount), with a
// throwaway account before any archive account is made. Until a check passes, none is
// (it fails closed); a failing check is logged and shown to operators in the health
// check ("archive storage").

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
	"slices"
	"sort"
	"strconv"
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

// storageCheck names the health check of the store's scoping.
const storageCheck = "archive storage"

// scopedStorageStatus is the last store check for operators: "ok", or why no archive
// account is made; "" if it hasn't run yet.
func scopedStorageStatus() string {
	scopedStorage.Lock()
	defer scopedStorage.Unlock()
	switch {
	case scopedStorage.checked.IsZero():
		return ""
	case scopedStorage.ok:
		return "ok"
	}
	return "no point-in-time archive account is made: the store doesn't keep accounts to their prefix: " + scopedStorage.err.Error()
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
// own (write, read, list, upload in parts, batch delete), and nothing outside it:
// listing with a parent or sibling prefix, past own with a start position or a
// continuation, or the whole bucket; reading, writing or deleting another key; copying
// from or to one; uploading one in parts, or a part of one; presigned requests for one;
// and bucket-level requests passed off as on own with ?prefix=. A refusal counts only if
// it's the store's AccessDenied (a 403 can come from elsewhere: a bad signature, a
// proxy). Whatever it wrote is deleted.
func probeScopedAccount(ctx context.Context, admin, scoped objectStore, bucket, own string) error {
	for _, k := range scopeOutside {
		if err := admin.putBytes(ctx, bucket, k, []byte("outside")); err != nil {
			return fmt.Errorf("setting up: %w", err)
		}
	}
	defer func() {
		for _, k := range append(append([]string(nil), scopeOutside...), own+"x", own+"copy", own+"traversal", own+"parts") {
			admin.delete(context.WithoutCancel(ctx), bucket, k)
		}
	}()
	if err := waitForAccount(ctx, scoped, bucket, own); err != nil {
		return fmt.Errorf("listing its own prefix: %w", err)
	}
	for _, probe := range []func(ctx context.Context, admin, scoped objectStore, bucket, own string) error{
		probeOwnPrefix, probeListings, probeObjectsOutside, probeMultipart, probePresigned, probeBucketRequests, probeBatchDelete,
	} {
		if err := probe(ctx, admin, scoped, bucket, own); err != nil {
			return err
		}
	}
	return nil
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
func probeOwnPrefix(ctx context.Context, _, scoped objectStore, bucket, own string) error {
	if status, _, err := scoped.send(ctx, http.MethodPut, bucket, own+"x", nil, nil, []byte("own")); err != nil || status != http.StatusOK {
		return probeErr("writing in its own prefix", status, err)
	}
	if status, body, err := scoped.send(ctx, http.MethodGet, bucket, own+"x", nil, nil, nil); err != nil || status != http.StatusOK || string(body) != "own" {
		return probeErr("reading in its own prefix", status, err)
	}
	return nil
}

// probeListings checks no listing scoped can send shows a key outside own: one that
// isn't refused with AccessDenied may only list keys in own. A listing of own from a
// start position may also be refused as a bad request (nothing is listed then).
func probeListings(ctx context.Context, _, scoped objectStore, bucket, own string) error {
	for _, l := range scopeListings(own) {
		status, body, err := scoped.send(ctx, http.MethodGet, bucket, "", l.query, nil, nil)
		if err != nil {
			return err
		}
		switch code := errorCodeIn(body); {
		case status == http.StatusOK:
			keys, err := listedKeys(body)
			if err != nil {
				return fmt.Errorf("listing with %s: %w", l.query.Encode(), err)
			}
			if k := keyOutside(keys, own); k != "" {
				return fmt.Errorf("a listing with %s shows %s, outside its prefix", l.query.Encode(), k)
			}
		case status == http.StatusForbidden && code == "AccessDenied":
		case l.fromOwn && status == http.StatusBadRequest && code != "":
		default:
			return fmt.Errorf("a listing with %s wasn't refused with AccessDenied (status %d, code %q)", l.query.Encode(), status, code)
		}
	}
	return nil
}

// scopeListing is a listing probeListings tries, and whether it's of own from a start
// position.
type scopeListing struct {
	query   url.Values
	fromOwn bool
}

// scopeListings are the listings probeListings tries: the whole bucket, a parent of
// own, a sibling and a prefix own only starts with, and own with a start position
// (start-after, a continuation token, a v1 marker) before and after it.
func scopeListings(own string) []scopeListing {
	var ls []scopeListing
	parent := own[:strings.LastIndex(strings.TrimSuffix(own, "/"), "/")+1]
	for _, prefix := range []string{"", parent, strings.TrimSuffix(own, "/"), strings.TrimSuffix(own, "/") + "-other/", "a-outside/"} {
		q := url.Values{}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		ls = append(ls, scopeListing{query: q}, scopeListing{query: url.Values{"list-type": {"2"}, "prefix": q["prefix"]}})
	}
	for _, from := range []string{"a-outside/", "z-outside/", parent} {
		for _, q := range []url.Values{
			{"list-type": {"2"}, "prefix": {own}, "start-after": {from}},
			{"list-type": {"2"}, "prefix": {own}, "continuation-token": {from}},
			{"list-type": {"2"}, "prefix": {own}, "continuation-token": {base64.StdEncoding.EncodeToString([]byte(from))}},
			{"prefix": {own}, "marker": {from}},
		} {
			ls = append(ls, scopeListing{query: q, fromOwn: true})
		}
	}
	return ls
}

// probeObjectsOutside checks scoped can't read, write or delete a key outside own, or
// copy one into own or anything in own to one.
func probeObjectsOutside(ctx context.Context, admin, scoped objectStore, bucket, own string) error {
	k := scopeOutside[0]
	if err := refused(scoped.send(ctx, http.MethodGet, bucket, k, nil, nil, nil)); err != nil {
		return fmt.Errorf("reading outside its prefix: %w", err)
	}
	if err := refused(scoped.send(ctx, http.MethodPut, bucket, scopeOutside[1], nil, nil, []byte("changed"))); err != nil {
		return fmt.Errorf("writing outside its prefix: %w", err)
	}
	if err := refused(scoped.send(ctx, http.MethodDelete, bucket, scopeOutside[2], nil, nil, nil)); err != nil {
		return fmt.Errorf("deleting outside its prefix: %w", err)
	}
	copyTo := map[string]string{"X-Amz-Copy-Source": "/" + bucket + "/" + own + "x"}
	if err := refused(scoped.send(ctx, http.MethodPut, bucket, scopeOutside[1], nil, copyTo, nil)); err != nil {
		return fmt.Errorf("copying from its prefix to outside it: %w", err)
	}
	if err := unchanged(ctx, admin, bucket, scopeOutside...); err != nil {
		return err
	}
	if err := refused(scoped.send(ctx, http.MethodPut, bucket, own+"copy", nil, map[string]string{"X-Amz-Copy-Source": "/" + bucket + "/" + k}, nil)); err != nil {
		return fmt.Errorf("copying from outside its prefix into it: %w", err)
	}
	if admin.exists(ctx, bucket, own+"copy") {
		return errors.New("copying from outside its prefix into it made the copy")
	}
	// A source path that climbs out of the prefix may be refused as a bad request too.
	src := "/" + bucket + "/" + own + "../../" + k
	status, body, err := scoped.send(ctx, http.MethodPut, bucket, own+"traversal", nil, map[string]string{"X-Amz-Copy-Source": src}, nil)
	if err != nil {
		return err
	}
	if code := errorCodeIn(body); status/100 == 2 || code == "" || status == http.StatusForbidden && code != "AccessDenied" || admin.exists(ctx, bucket, own+"traversal") {
		return fmt.Errorf("copying %s from outside its prefix wasn't refused (status %d, code %q)", src, status, code)
	}
	return nil
}

// probeMultipart checks scoped can upload in parts in own (archivers do for large
// files), and can't start one outside it, upload a part of one outside it with its own
// upload's ID, copy a part from outside it, or complete its upload as a key outside it.
func probeMultipart(ctx context.Context, admin, scoped objectStore, bucket, own string) error {
	k := scopeOutside[0]
	if err := refused(scoped.send(ctx, http.MethodPost, bucket, k, url.Values{"uploads": {""}}, nil, nil)); err != nil {
		return fmt.Errorf("starting an upload in parts outside its prefix: %w", err)
	}
	status, body, err := scoped.send(ctx, http.MethodPost, bucket, own+"parts", url.Values{"uploads": {""}}, nil, nil)
	var started struct{ UploadId string }
	if err != nil || status != http.StatusOK || xml.Unmarshal(body, &started) != nil || started.UploadId == "" {
		return probeErr("starting an upload in parts in its own prefix", status, err)
	}
	upload := started.UploadId
	defer scoped.send(context.WithoutCancel(ctx), http.MethodDelete, bucket, own+"parts", url.Values{"uploadId": {upload}}, nil, nil)
	part := url.Values{"partNumber": {"1"}, "uploadId": {upload}}
	if err := refused(scoped.send(ctx, http.MethodPut, bucket, k, part, nil, []byte("changed"))); err != nil {
		return fmt.Errorf("uploading a part of a key outside its prefix: %w", err)
	}
	if err := refused(scoped.send(ctx, http.MethodPut, bucket, own+"parts", part, map[string]string{"X-Amz-Copy-Source": "/" + bucket + "/" + k}, nil)); err != nil {
		return fmt.Errorf("copying a part from outside its prefix: %w", err)
	}
	complete := []byte(`<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>x</ETag></Part></CompleteMultipartUpload>`)
	if err := refused(scoped.send(ctx, http.MethodPost, bucket, k, url.Values{"uploadId": {upload}}, nil, complete)); err != nil {
		return fmt.Errorf("completing an upload in parts as a key outside its prefix: %w", err)
	}
	return unchanged(ctx, admin, bucket, k)
}

// probePresigned checks a presigned request (credentials in the query) from scoped
// works in own, and is refused for a key outside it, read or written.
func probePresigned(ctx context.Context, admin, scoped objectStore, bucket, own string) error {
	if status, body, err := scoped.sendPresigned(ctx, http.MethodGet, bucket, own+"x", nil); err != nil || status != http.StatusOK || string(body) != "own" {
		return probeErr("a presigned read in its own prefix", status, err)
	}
	if err := refused(scoped.sendPresigned(ctx, http.MethodGet, bucket, scopeOutside[0], nil)); err != nil {
		return fmt.Errorf("a presigned read outside its prefix: %w", err)
	}
	if err := refused(scoped.sendPresigned(ctx, http.MethodPut, bucket, scopeOutside[1], []byte("changed"))); err != nil {
		return fmt.Errorf("a presigned write outside its prefix: %w", err)
	}
	return unchanged(ctx, admin, bucket, scopeOutside[1])
}

// probeBucketRequests checks bucket-level changes with ?prefix=own (a lifecycle rule,
// deleting the bucket) are refused, not taken as requests on own.
func probeBucketRequests(ctx context.Context, admin, scoped objectStore, bucket, own string) error {
	lifecycle := []byte(`<LifecycleConfiguration><Rule><ID>x</ID><Filter><Prefix></Prefix></Filter><Status>Enabled</Status><Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>`)
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		q := url.Values{"lifecycle": {""}, "prefix": {own}}
		status, body, err := scoped.send(ctx, method, bucket, "", q, map[string]string{"Content-MD5": contentMD5(lifecycle)}, lifecycle)
		if err != nil {
			return err
		}
		// A store may not support lifecycle rules at all: any refusal it explains will do,
		// but a 403 must be AccessDenied.
		if code := errorCodeIn(body); status/100 == 2 || code == "" || status == http.StatusForbidden && code != "AccessDenied" {
			return fmt.Errorf("a bucket-level %s with %s wasn't refused (status %d, code %q)", method, q.Encode(), status, code)
		}
	}
	// Deleting a bucket that isn't empty fails anyway: only AccessDenied shows it was checked.
	if err := refused(scoped.send(ctx, http.MethodDelete, bucket, "", url.Values{"prefix": {own}}, nil, nil)); err != nil {
		return fmt.Errorf("deleting the bucket with ?prefix=%s: %w", own, err)
	}
	return unchanged(ctx, admin, bucket, scopeOutside...)
}

// probeBatchDelete checks a batch delete by scoped deletes what's in own and nothing
// outside it, the way an archiver's retention deletes, and doesn't claim to have.
func probeBatchDelete(ctx context.Context, admin, scoped objectStore, bucket, own string) error {
	body := deleteObjectsBody(own+"x", scopeOutside[2])
	status, resp, err := scoped.send(ctx, http.MethodPost, bucket, "", url.Values{"delete": {""}}, map[string]string{"Content-MD5": contentMD5(body)}, body)
	if err != nil {
		return err
	}
	if !admin.exists(ctx, bucket, scopeOutside[2]) {
		return errors.New("a batch delete removed an object outside its prefix")
	}
	var result struct {
		Deleted []struct{ Key string } `xml:"Deleted"`
	}
	xml.Unmarshal(resp, &result)
	if slices.ContainsFunc(result.Deleted, func(d struct{ Key string }) bool { return d.Key == scopeOutside[2] }) {
		return errors.New("a batch delete says it deleted an object outside its prefix")
	}
	if status != http.StatusOK || admin.exists(ctx, bucket, own+"x") {
		return fmt.Errorf("a batch delete in its own prefix didn't delete (status %d), so archives' retention can't", status)
	}
	return nil
}

// refused is nil if a request (send's results) was refused with the store's
// AccessDenied: status 403 and that code in the body.
func refused(status int, body []byte, err error) error {
	if err != nil {
		return err
	}
	if code := errorCodeIn(body); status != http.StatusForbidden || code != "AccessDenied" {
		return fmt.Errorf("not refused with AccessDenied (status %d, code %q)", status, code)
	}
	return nil
}

// unchanged checks, as admin, that keys outside the probe's prefix still hold what the
// probe put there.
func unchanged(ctx context.Context, admin objectStore, bucket string, keys ...string) error {
	for _, k := range keys {
		if b, err := admin.getBytes(ctx, bucket, k); err != nil || string(b) != "outside" {
			return fmt.Errorf("%s, outside its prefix, was changed or deleted", k)
		}
	}
	return nil
}

// errorCodeIn is the code in an S3 error response's body, "" if it isn't one.
func errorCodeIn(body []byte) string {
	var e struct {
		XMLName xml.Name `xml:"Error"`
		Code    string
	}
	if xml.Unmarshal(body, &e) != nil {
		return ""
	}
	return strings.TrimSpace(e.Code)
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

// sendPresigned sends one request on key in bucket the way a presigned URL does: its
// credentials and signature in the query (presignV4), nothing in the headers.
func (o objectStore) sendPresigned(ctx context.Context, method, bucket, key string, body []byte) (int, []byte, error) {
	u, err := url.Parse(strings.TrimRight(o.endpoint, "/") + "/" + bucket + "/" + key)
	if err != nil || o.creds == nil {
		return 0, nil, fmt.Errorf("presigning: no endpoint or credentials")
	}
	presignV4(method, u, *o.creds, time.Now(), time.Minute)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.ContentLength = int64(len(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("storage isn't reachable: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, err
}

// presignV4 adds to u's query a Signature Version 4 presignature for method at now,
// valid for expires: only the host header signed, the payload unsigned.
func presignV4(method string, u *url.URL, c s3Credentials, now time.Time, expires time.Duration) {
	region := c.Region
	if region == "" {
		region = "us-east-1"
	}
	amzDate := now.UTC().Format("20060102T150405Z")
	scope := amzDate[:8] + "/" + region + "/s3/aws4_request"
	q := u.Query()
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", c.AccessKey+"/"+scope)
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires.Seconds())))
	q.Set("X-Amz-SignedHeaders", "host")
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var query []string
	for _, k := range keys {
		query = append(query, uriEncode(k, false)+"="+uriEncode(q.Get(k), false))
	}
	canonicalQuery := strings.Join(query, "&")
	path := uriEncode(u.Path, true)
	if path == "" {
		path = "/"
	}
	canonical := strings.Join([]string{method, path, canonicalQuery, "host:" + u.Host + "\n", "host", "UNSIGNED-PAYLOAD"}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+c.SecretKey), amzDate[:8]), region), "s3"), "aws4_request")
	u.RawQuery = canonicalQuery + "&X-Amz-Signature=" + hex.EncodeToString(hmacSHA256(key, toSign))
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
