package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huy090202/auth-gate/internal/testapi"
)

// oneTickClock ticks once and then never again, so a run starts exactly one
// verification and then waits until its context is cancelled.
type oneTickClock struct{}

type oneTick struct{ c chan time.Time }

func (oneTickClock) Now() time.Time { return time.Now() }

func (oneTickClock) NewTicker(time.Duration) Ticker {
	c := make(chan time.Time, 1)
	c <- time.Now()
	return oneTick{c}
}

func (t oneTick) C() <-chan time.Time { return t.c }
func (oneTick) Stop()                 {}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func TestCapsRefuseBeforeCreating(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"-base-url", srv.URL, "-rates", "60"},
		Deps{AdminKey: "admin", Clock: oneTickClock{}, Stdout: &out, Stderr: &errOut})
	if code != 2 {
		t.Errorf("exit code = %d, want 2; stderr: %s", code, errOut.String())
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("server saw %d requests, want 0", n)
	}
}

func TestCleanupRunsOnCancel(t *testing.T) {
	const (
		clientID  = "client-id-x9"
		clientKey = "client-key-secret"
	)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var (
		mu             sync.Mutex
		seeded         = map[string]bool{}
		subjectDeletes = map[string]int{}
		clientDeletes  int
		verifications  atomic.Int32
	)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/api/clients", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]string{"clientId": clientID, "accessKey": clientKey})
	})
	mux.HandleFunc("PATCH /admin/api/clients/{id}", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{})
	})
	mux.HandleFunc("POST /verify/api/factors/pin", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ SubjectID, PIN string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seeded[body.SubjectID] = true
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /verify/api/factors/recovery-codes", func(w http.ResponseWriter, _ *http.Request) {
		codes := slices.Repeat([]string{"AAAAA-AAAAA"}, 10)
		writeJSON(w, http.StatusCreated, map[string]any{"codes": codes, "recoveryCodesLeft": 10})
	})
	mux.HandleFunc("POST /verify/api/webauthn/registrations", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{
			"registrationId": "reg-1",
			"publicKey": map[string]any{
				"challenge": "Y2hhbGxlbmdl",
				"rp":        map[string]string{"id": "loadtest.local", "name": "loadtest"},
				"user":      map[string]string{"id": "dXNlcg", "name": "u", "displayName": "u"},
			},
		})
	})
	mux.HandleFunc("POST /verify/api/webauthn/registrations/{id}", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]string{"credentialId": "cred-1"})
	})
	// The first verification of the first rate cancels the run.
	verification := func(w http.ResponseWriter, _ *http.Request) {
		verifications.Add(1)
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	mux.HandleFunc("POST /verify/api/challenges", verification)
	mux.HandleFunc("GET /verify/api/factors/{subjectId}", verification)
	mux.HandleFunc("DELETE /admin/api/clients/{id}/subjects/{subjectId}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		subjectDeletes[r.PathValue("subjectId")]++
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /admin/api/clients/{id}", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		clientDeletes++
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var out, errOut bytes.Buffer
	run(ctx, []string{
		"-base-url", srv.URL, "-rates", "1", "-step", "1m", "-subjects", "4",
		"-out", filepath.Join(t.TempDir(), "loadtest.json"),
	}, Deps{AdminKey: "admin", Clock: oneTickClock{}, Stdout: &out, Stderr: &errOut})

	if verifications.Load() == 0 {
		t.Fatalf("no verification reached the server; stdout: %s stderr: %s", out.String(), errOut.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seeded) != 4 {
		t.Errorf("seeded %d subjects, want 4", len(seeded))
	}
	for s := range seeded {
		if subjectDeletes[s] != 1 {
			t.Errorf("subject deleted %d times, want 1", subjectDeletes[s])
		}
	}
	if len(subjectDeletes) != len(seeded) {
		t.Errorf("deleted %d subjects, want %d", len(subjectDeletes), len(seeded))
	}
	if clientDeletes != 1 {
		t.Errorf("client deleted %d times, want 1", clientDeletes)
	}
	all := out.String() + errOut.String()
	for _, secret := range []string{clientID, clientKey, "lt-"} {
		if strings.Contains(all, secret) {
			t.Errorf("output contains %q:\n%s", secret, all)
		}
	}
	for _, line := range []string{"ok subjects purged", "ok client deleted"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("stdout lacks %q:\n%s", line, out.String())
		}
	}
}

func TestCleanupModeDeletesOnlyLoadtestClients(t *testing.T) {
	var (
		mu      sync.Mutex
		deleted []string
	)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/api/clients", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			writeJSON(w, http.StatusOK, map[string]any{
				"clients": []map[string]string{
					{"clientId": "id-1", "name": "loadtest-1"},
					{"clientId": "id-smoke", "name": "smoke"},
				},
				"nextCursor": "page 2",
			})
			return
		}
		if c := r.URL.Query().Get("cursor"); c != "page 2" {
			t.Errorf("cursor = %q, want page 2", c)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"clients": []map[string]string{{"clientId": "id-2", "name": "loadtest-2"}},
		})
	})
	mux.HandleFunc("DELETE /admin/api/clients/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		deleted = append(deleted, r.PathValue("id"))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"-base-url", srv.URL, "-cleanup"},
		Deps{AdminKey: "admin", Clock: oneTickClock{}, Stdout: &out, Stderr: &errOut})
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, errOut.String())
	}
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(deleted)
	if !slices.Equal(deleted, []string{"id-1", "id-2"}) {
		t.Errorf("deleted %v, want [id-1 id-2]", deleted)
	}
}

func TestTransportErrorHidesSubjectID(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		// Drop the connection without an answer: the client sees a transport error.
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}))
	defer srv.Close()
	api, err := testapi.New(srv.URL, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	d := &driver{api: api, deps: Deps{Clock: realClock{}, Stdout: io.Discard, Stderr: &errOut}}
	rec := &recorder{dropped: map[string]int{}}

	d.verify(context.Background(), kindFactors, Subject{ID: "lt-0123456789ab"}, rec)

	if hits.Load() == 0 {
		t.Fatal("the factors request never reached the server")
	}
	if len(rec.samples) != 1 || rec.samples[0].Expected || rec.samples[0].Status != 0 {
		t.Errorf("samples = %+v, want one unexpected transport error", rec.samples)
	}
	if !strings.Contains(errOut.String(), "unexpected: factors factors") {
		t.Errorf("stderr lacks the unexpected note: %q", errOut.String())
	}
	if strings.Contains(errOut.String(), "lt-") {
		t.Errorf("stderr names the subject: %q", errOut.String())
	}
}
