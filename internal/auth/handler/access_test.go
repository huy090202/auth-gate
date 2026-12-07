package handler_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/huy090202/auth-gate/internal/platform/ratelimit"
)

// captureLog routes the default slog logger to a JSON buffer for one test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// lastAccess returns the only "access" line in buf.
func lastAccess(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) != nil {
			t.Fatalf("log line is not JSON: %q", l)
		}
		if m["msg"] == "access" {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one access line, got %d in %q", len(found), buf)
	}
	return found[0]
}

// The load test reads route, status and ms as Logs Insights fields.
func TestAccessLineFields(t *testing.T) {
	e := newEnv(t)
	_, key := e.newClient(t, fast())
	if w := do(e.verify, http.MethodPost, "/api/factors/pin", key, `{"subjectId":"u1","pin":"493817"}`); w.Code != http.StatusCreated {
		t.Fatalf("enroll: %d %s", w.Code, w.Body)
	}
	w := do(e.verify, http.MethodPost, "/api/challenges", key, `{"subjectId":"u1","purpose":"login","factor":"pin"}`)
	var ch struct {
		ChallengeID string `json:"challengeId"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &ch) != nil {
		t.Fatalf("challenge: %d %s", w.Code, w.Body)
	}
	buf := captureLog(t)
	// A wrong PIN on a live challenge answers 400 verification_failed.
	if w := do(e.verify, http.MethodPost, "/api/challenges/"+ch.ChallengeID+"/verify", key, `{"pin":"000000"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("verify: %d %s", w.Code, w.Body)
	}
	line := lastAccess(t, buf)
	if line["route"] != "POST /api/challenges/{challengeId}/verify" || line["status"] != float64(400) {
		t.Fatalf("line = %v", line)
	}
	if _, ok := line["ms"].(float64); !ok {
		t.Fatalf("ms is not a number: %v", line["ms"])
	}
}

// An access line is read by operators, so it must not name a subject, key or client.
func TestAccessLineNeverCarriesIdentifiers(t *testing.T) {
	e := newEnv(t)
	c, key := e.newClient(t, fast())
	buf := captureLog(t)
	if w := do(e.verify, http.MethodGet, "/api/factors/subj-SECRET", key, ""); w.Code != http.StatusOK {
		t.Fatalf("factors: %d %s", w.Code, w.Body)
	}
	lastAccess(t, buf)
	for _, secret := range []string{"subj-SECRET", key, c.ID} {
		if strings.Contains(buf.String(), secret) {
			t.Fatalf("log carries %q: %s", secret, buf)
		}
	}
}

func TestAccessLineOn401(t *testing.T) {
	e := newEnv(t)
	buf := captureLog(t)
	if w := do(e.verify, http.MethodGet, "/api/factors/u1", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("code %d", w.Code)
	}
	line := lastAccess(t, buf)
	if line["status"] != float64(401) || (line["route"] != "unmatched" && line["route"] != "GET /api/factors/{subjectId}") {
		t.Fatalf("line = %v", line)
	}
}

func TestAccessLineOn429(t *testing.T) {
	e := newEnv(t)
	_, key := e.newClient(t, ratelimit.Settings{Burst: 1, PerSecond: 0.5})
	e.call(key)
	buf := captureLog(t)
	if w := e.call(key); w.Code != http.StatusTooManyRequests {
		t.Fatalf("code %d", w.Code)
	}
	if line := lastAccess(t, buf); line["status"] != float64(429) {
		t.Fatalf("line = %v", line)
	}
}
