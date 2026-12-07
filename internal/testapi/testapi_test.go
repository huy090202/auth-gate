package testapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDoReturnsStatusWithoutError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c, err := New(srv.URL, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	status, _, err := c.Do(context.Background(), http.MethodGet, "/api/factors/x", "k", nil)
	if err != nil || status != http.StatusTooManyRequests {
		t.Fatalf("status %d, err %v; want 429, nil", status, err)
	}
}

func TestCallRejectsWrongStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	c, err := New(srv.URL, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	err = c.Call(context.Background(), http.MethodGet, "/x", "", nil, http.StatusOK, nil)
	if err == nil || !strings.Contains(err.Error(), "status 400, want 200") {
		t.Fatalf("err = %v, want status 400, want 200", err)
	}
}

func TestLocalPrefixes(t *testing.T) {
	c, err := New("http://localhost:1", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"/api/clients":           "/admin/api/clients",
		"/api/owners?ids=a":      "/admin/api/owners?ids=a",
		"/.well-known/jwks.json": "/jwks/.well-known/jwks.json",
		"/api/challenges":        "/verify/api/challenges",
	} {
		if got := strings.TrimPrefix(c.url(path), c.Base); got != want {
			t.Errorf("url(%q) = %q, want %q", path, got, want)
		}
	}
}
