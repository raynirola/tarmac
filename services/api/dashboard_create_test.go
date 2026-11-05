package main

import (
	"errors"
	"net/http/httptest"
	"testing"
)

func TestDoneKeepsQuery(t *testing.T) {
	w := httptest.NewRecorder()
	done(w, httptest.NewRequest("POST", "/p/shop/production/services", nil), "/p/shop/production/services/new?kind=postgres", errors.New("name taken"), "")
	if got, want := w.Header().Get("Location"), "/p/shop/production/services/new?kind=postgres&error=name+taken"; got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}

func TestEngineTileNames(t *testing.T) {
	for _, c := range []struct{ name, category, short, blurb string }{
		{"S3-compatible object storage (SeaweedFS)", "storage", "SeaweedFS", "S3-compatible buckets"},
		{"Valkey (Redis-compatible)", "cache", "Valkey", "Redis-compatible"},
		{"PostgreSQL", "database", "PostgreSQL", "SQL database"},
	} {
		e := engineChoice{Name: c.name, Category: c.category}
		if e.Short() != c.short || e.Blurb() != c.blurb {
			t.Errorf("%q: got %q / %q, want %q / %q", c.name, e.Short(), e.Blurb(), c.short, c.blurb)
		}
	}
}
