package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/huy090202/auth-gate/internal/auth/token"
)

// Why: the prod smoke runs on the live table with a long-lived key, so it must prove a real
// round trip (challenge, verify, signed token) and never leak the key or the PIN.

const (
	testKey     = "client-key-SECRET-1234"
	testPIN     = "483920"
	testSubject = "smoke-prod-subject"
	testChallID = "chal-1"
)

// fake is an AuthGate stand-in. The httptest address is local, so the client prefixes the role
// (/verify, /jwks) exactly as `make dev` does.
type fake struct {
	iss, sub, purpose string // token claims; iss "" means the server's own URL
	verifyStatus      int    // 0 means 200
	srv               *httptest.Server
}

func newFake(t *testing.T, f *fake) *httptest.Server {
	t.Helper()
	signer, err := token.NewLocalSigner("k1")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/verify/api/challenges", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-internal-access-key") != testKey {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b["factor"] != "pin" || b["subjectId"] != testSubject {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"challengeId":"` + testChallID + `"}`))
	})
	mux.HandleFunc("/verify/api/challenges/"+testChallID+"/verify", func(w http.ResponseWriter, r *http.Request) {
		if f.verifyStatus != 0 {
			w.WriteHeader(f.verifyStatus)
			_, _ = w.Write([]byte(`{"error":"x"}`))
			return
		}
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b["pin"] != testPIN {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"verification_failed"}`))
			return
		}
		iss := f.iss
		if iss == "" {
			iss = f.srv.URL
		}
		now := time.Now()
		tok, err := token.Issue(r.Context(), signer, token.Claims{
			Issuer: iss, Subject: f.sub, Audience: "client-id-1", Purpose: f.purpose, JTI: testChallID,
			AMR: []string{"pin"}, IssuedAt: now, ExpiresAt: now.Add(5 * time.Minute),
		})
		if err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "factor": "pin"})
	})
	mux.HandleFunc("/jwks/.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		set, err := token.JWKS(r.Context(), signer)
		if err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(set)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f.srv
}

func TestRunOK(t *testing.T) {
	srv := newFake(t, &fake{sub: testSubject, purpose: purpose})
	if err := run(context.Background(), srv.URL, testKey, testSubject, testPIN, srv.Client()); err != nil {
		t.Fatalf("run: %v", err)
	}
}

func TestRunWrongIssuer(t *testing.T) {
	srv := newFake(t, &fake{iss: "https://evil.example", sub: testSubject, purpose: purpose})
	if err := run(context.Background(), srv.URL, testKey, testSubject, testPIN, srv.Client()); err == nil {
		t.Fatal("want an error for a token from another issuer")
	}
}

func TestRunWrongSubject(t *testing.T) {
	srv := newFake(t, &fake{sub: "someone-else", purpose: purpose})
	if err := run(context.Background(), srv.URL, testKey, testSubject, testPIN, srv.Client()); err == nil {
		t.Fatal("want an error for a token of another subject")
	}
}

func TestRunVerifyRefused(t *testing.T) {
	srv := newFake(t, &fake{sub: testSubject, purpose: purpose, verifyStatus: http.StatusUnauthorized})
	err := run(context.Background(), srv.URL, testKey, testSubject, testPIN, srv.Client())
	if err == nil {
		t.Fatal("want an error when verify answers 401")
	}
	if strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), testPIN) {
		t.Fatalf("error leaks the key or the PIN: %v", err)
	}
}
