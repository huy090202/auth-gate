package handler

import (
	"log/slog"
	"net/http"
	"time"
)

// accessLog writes one line per request: the matched route, the status and the
// duration in milliseconds. It logs nothing else, so no subject, key, client id,
// address, path value or query reaches the log. Logs Insights reads the three
// fields from the JSON line. The route comes from mux, so a request refused
// before the mux runs (401, 429) still names the route it would have reached.
func accessLog(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		_, route := mux.Handler(r)
		if route == "" {
			route = "unmatched"
		}
		slog.Info("access", "route", route, "status", rec.status, "ms", time.Since(start).Milliseconds())
	})
}

// statusRecorder remembers the status code the handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}
