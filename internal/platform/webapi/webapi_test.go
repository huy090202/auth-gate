package webapi

import (
	"github.com/huy090202/auth-gate/internal/platform/authgate"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Why: a state-changing request that is not JSON is how a cross-site form post looks.
func TestRequireJSON(t *testing.T) {
	h := RequireJSON(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	cases := []struct {
		method, ctype string
		want          int
	}{
		{"POST", "text/plain", 415},
		{"POST", "", 415},
		{"POST", "application/json; charset=utf-8", 204},
		{"POST", "application/json", 204},
		{"GET", "", 204},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.method, "/api/x", strings.NewReader("{}"))
		if c.ctype != "" {
			r.Header.Set("Content-Type", c.ctype)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s %q = %d, want %d", c.method, c.ctype, w.Code, c.want)
		}
		if c.want == 415 && !strings.Contains(w.Body.String(), "unsupported_media_type") {
			t.Errorf("415 body = %s", w.Body)
		}
	}
}

// Why: the web apps need the reason to show a specific message; the allow-list must carry it.
func TestAuthGateErrorPassesFieldAndReason(t *testing.T) {
	err := AuthGateError(&authgate.Error{Status: 400, Code: "invalid_client",
		Extra: map[string]any{"field": "relatedOrigins", "reason": "too_many_labels", "secret": "x"}})
	w := httptest.NewRecorder()
	WriteErr(w, err)
	body := w.Body.String()
	if w.Code != 400 || !strings.Contains(body, `"field":"relatedOrigins"`) || !strings.Contains(body, `"reason":"too_many_labels"`) {
		t.Fatalf("answer = %d %s", w.Code, body)
	}
	if strings.Contains(body, "secret") {
		t.Fatalf("an unlisted field was passed on: %s", body)
	}
}

// Why: field and reason belong to invalid_client only; another AuthGate error must not widen what reaches the browser.
func TestAuthGateErrorKeepsFieldAndReasonForInvalidClient(t *testing.T) {
	err := AuthGateError(&authgate.Error{Status: 400, Code: "invalid_pin",
		Extra: map[string]any{"field": "relatedOrigins", "reason": "too_many_labels", "attemptsRemaining": 2}})
	w := httptest.NewRecorder()
	WriteErr(w, err)
	body := w.Body.String()
	if strings.Contains(body, "field") || strings.Contains(body, "reason") {
		t.Fatalf("field or reason passed for another code: %s", body)
	}
	if !strings.Contains(body, `"attemptsRemaining":2`) {
		t.Fatalf("attemptsRemaining lost: %s", body)
	}
}
