// A test of the DNS-over-TLS lookup itself (domains_dns.go), against a resolver served
// here: queries go over TLS to the resolver configured, never in the clear or to the
// system's, and its certificate is verified.

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"io"
	"math/big"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// TestDoTLookup checks a lookup fails while the resolver's certificate isn't trusted or
// isn't for its name, and succeeds, through that resolver, once it is.
func TestDoTLookup(t *testing.T) {
	cert, pool := testCert(t, "127.0.0.1")
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Skip("can't listen:", err)
	}
	defer ln.Close()
	var queries atomic.Int32
	go serveDoT(ln, "tarmac-abc", &queries)
	addr := ln.Addr().String()
	lookup := func(r dotResolver) ([]string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return r.lookupTXT(ctx, "_tarmac.www.example.com")
	}

	if _, err := lookup(dotResolver{addr: addr, serverName: "127.0.0.1"}); err == nil {
		t.Error("looked up through a resolver whose certificate isn't trusted")
	}
	if _, err := lookup(dotResolver{addr: addr, serverName: "dns.example", rootCAs: pool}); err == nil {
		t.Error("looked up through a resolver whose certificate is for another name")
	}
	if n := queries.Load(); n != 0 {
		t.Errorf("%d queries reached a resolver that wasn't verified", n)
	}
	got, err := lookup(dotResolver{addr: addr, serverName: "127.0.0.1", rootCAs: pool})
	if err != nil || !slices.Equal(got, []string{"tarmac-abc"}) {
		t.Errorf("trusted resolver: %v, %v", got, err)
	}
	if queries.Load() == 0 {
		t.Error("the answer didn't come from the configured resolver")
	}
}

// testCert makes a self-signed certificate for ip, and a pool that trusts it.
func testCert(t *testing.T, ip string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test resolver"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP(ip)}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

// serveDoT answers DNS over TLS on ln, as over TCP (each message after its length):
// every query with one TXT record, txt. It counts the queries it reads.
func serveDoT(ln net.Listener, txt string, queries *atomic.Int32) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			for {
				var size [2]byte
				if _, err := io.ReadFull(c, size[:]); err != nil {
					return
				}
				q := make([]byte, binary.BigEndian.Uint16(size[:]))
				if _, err := io.ReadFull(c, q); err != nil {
					return
				}
				queries.Add(1)
				resp := txtAnswer(q, txt)
				if resp == nil {
					return
				}
				c.Write(binary.BigEndian.AppendUint16(nil, uint16(len(resp))))
				c.Write(resp)
			}
		}()
	}
}

// txtAnswer is the response to DNS query q (one question) with one TXT record, txt;
// nil if q isn't a query it can read.
func txtAnswer(q []byte, txt string) []byte {
	if len(q) < 12 {
		return nil
	}
	end := 12
	for end < len(q) && q[end] != 0 {
		end += int(q[end]) + 1
	}
	end += 5 // the root label, then type and class
	if end > len(q) {
		return nil
	}
	resp := []byte{q[0], q[1], 0x80 | q[2]&0x01, 0x80, 0, 1, 0, 1, 0, 0, 0, 0}
	resp = append(resp, q[12:end]...)
	resp = append(resp, 0xc0, 12, 0, 16, 0, 1, 0, 0, 0, 60) // the question's name, TXT, IN, a minute
	resp = binary.BigEndian.AppendUint16(resp, uint16(len(txt)+1))
	return append(append(resp, byte(len(txt))), txt...)
}
