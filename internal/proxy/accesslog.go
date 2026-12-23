package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"api-gateway/internal/clock"
)

type logInfoKey struct{}

// logInfo collects what inner handlers learn about a request, for the access
// log line written when it finishes.
type logInfo struct {
	customer string
	backend  string
	retried  bool
}

// NoteCustomer records which customer sent the request, if it is being logged.
func NoteCustomer(ctx context.Context, id string) {
	if li, ok := ctx.Value(logInfoKey{}).(*logInfo); ok {
		li.customer = id
	}
}

// noteBackend records which backend served the request, if it is being logged.
func noteBackend(ctx context.Context, name string, retried bool) {
	if li, ok := ctx.Value(logInfoKey{}).(*logInfo); ok {
		li.backend = name
		li.retried = retried
	}
}

// AccessLog writes one JSON line per request, and passes its status and
// duration to observe, which may be nil. It logs the path but not the
// query string or any header: either may hold a key or a token.
func AccessLog(log *slog.Logger, clk clock.Clock, observe func(status int, d time.Duration)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := clk.Now()
			rec := &statusRecorder{ResponseWriter: w}
			li := &logInfo{}
			r = r.WithContext(context.WithValue(r.Context(), logInfoKey{}, li))

			aborted := true
			defer func() {
				status := rec.status
				if aborted {
					// The handler panicked, usually http.ErrAbortHandler from
					// ReverseProxy after the backend broke mid-response.
					// The panic carries on after this line is written.
					status = rec.statusOr(http.StatusBadGateway)
				}
				took := clk.Since(start)
				if observe != nil {
					observe(status, took)
				}
				level := slog.LevelInfo
				if status >= http.StatusInternalServerError {
					level = slog.LevelWarn
				}
				log.LogAttrs(r.Context(), level, "request",
					slog.String("request_id", RequestIDFrom(r.Context())),
					slog.String("method", r.Method),
					slog.String("path", r.URL.Path),
					slog.String("customer_id", li.customer),
					slog.Int("status", status),
					slog.Int64("bytes", rec.bytes),
					slog.Float64("duration_ms", float64(took.Microseconds())/1000),
					slog.String("backend", li.backend),
					slog.Bool("retried", li.retried),
					slog.Bool("aborted", aborted),
				)
			}()
			next.ServeHTTP(rec, r)
			aborted = false
			if rec.status == 0 {
				rec.status = http.StatusOK // nothing written: net/http sends 200
			}
		})
	}
}

// statusRecorder remembers the status and counts body bytes.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach Flush and friends on the real
// writer; ReverseProxy uses it to stream responses.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s *statusRecorder) statusOr(def int) int {
	if s.status != 0 {
		return s.status
	}
	return def
}
