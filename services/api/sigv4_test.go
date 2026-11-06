// Tests of SigV4 signing against AWS's published example, and of S3's URI encoding.

package main

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestSignV4AWSExample signs the GET Object example from AWS's Signature Version 4
// documentation and expects its signature.
func TestSignV4AWSExample(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	signV4Payload(req, s3Credentials{AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", Region: "us-east-1"},
		time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC), "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// TestURIEncode checks that paths keep their slashes and queries don't.
func TestURIEncode(t *testing.T) {
	if got := uriEncode("a b/c~d+e", true); got != "a%20b/c~d%2Be" {
		t.Errorf("path: %s", got)
	}
	if got := uriEncode("a/b", false); !strings.Contains(got, "%2F") {
		t.Errorf("query: %s", got)
	}
}
