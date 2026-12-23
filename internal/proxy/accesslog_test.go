package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"api-gateway/internal/clock"
	"api-gateway/internal/demobackend"
)

// capture returns a JSON logger and a function that decodes its lines.
func capture(t *testing.T) (*slog.Logger, func() []map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	return log, func() []map[string]any {
		var lines []map[string]any
		for l := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
			if l == "" {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(l), &m); err != nil {
				t.Fatalf("log line is not JSON: %q", l)
			}
			lines = append(lines, m)
		}
		return lines
	}
}

func TestAccessLogLine(t *testing.T) {
	log, lines := capture(t)
	clk := clock.NewFake(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	var status int
	var took time.Duration
	observe := func(s int, d time.Duration) { status, took = s, d }
	h := RequestID(AccessLog(log, clk, observe)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clk.Advance(1500 * time.Microsecond)
		NoteCustomer(r.Context(), "cust-1")
		noteBackend(r.Context(), "backend2:8081", true)
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("12345"))
	})))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/x?api_key=SECRET-Q", nil)
	req.Header.Set("X-API-Key", "SECRET-H")
	req.Header.Set(RequestIDHeader, "log-id")
	h.ServeHTTP(httptest.NewRecorder(), req)

	if status != http.StatusTeapot || took != 1500*time.Microsecond {
		t.Errorf("observed %d after %v, want 418 after 1.5 ms", status, took)
	}
	got := lines()
	if len(got) != 1 {
		t.Fatalf("got %d log lines, want 1", len(got))
	}
	l := got[0]
	want := map[string]any{
		"msg": "request", "request_id": "log-id", "method": "POST", "path": "/v1/x",
		"customer_id": "cust-1", "status": 418.0, "bytes": 5.0, "duration_ms": 1.5,
		"backend": "backend2:8081", "retried": true, "aborted": false,
	}
	for k, v := range want {
		if l[k] != v {
			t.Errorf("%s = %v, want %v", k, l[k], v)
		}
	}
}

func TestAccessLogNeverContainsSecrets(t *testing.T) {
	log, lines := capture(t)
	b := httptest.NewServer(demobackend.New("b").Handler())
	defer b.Close()
	h := AccessLog(log, clock.Real{}, nil)(New(newPool(t, b.URL), testOpts, discard()))
	gw := httptest.NewServer(h)
	defer gw.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, gw.URL+"/p?token=SECRET-Q", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", "SECRET-H")
	req.Header.Set("Authorization", "Bearer SECRET-A")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	raw, _ := json.Marshal(lines())
	if strings.Contains(string(raw), "SECRET") {
		t.Fatalf("log contains a secret: %s", raw)
	}
}

func TestAccessLogDefaultsTo200(t *testing.T) {
	log, lines := capture(t)
	h := AccessLog(log, clock.Real{}, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if s := lines()[0]["status"]; s != 200.0 {
		t.Fatalf("status = %v, want 200", s)
	}
}

func TestAccessLogRecordsAbortAndRepanics(t *testing.T) {
	log, lines := capture(t)
	h := AccessLog(log, clock.Real{}, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK) // the backend's headers were already sent
		panic(http.ErrAbortHandler)  //nolint:forbidigo // imitates ReverseProxy aborting a broken response
	}))

	func() {
		defer func() {
			if v := recover(); !errors.Is(v.(error), http.ErrAbortHandler) {
				t.Fatalf("recovered %v, want http.ErrAbortHandler passed on", v)
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	}()
	l := lines()[0]
	if l["aborted"] != true || l["status"] != 200.0 {
		t.Fatalf("log = %v, want aborted with the status already sent", l)
	}
}

func TestAccessLogKeepsFlush(t *testing.T) {
	h := AccessLog(slog.New(slog.DiscardHandler), clock.Real{}, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("Flush through the recorder: %v", err)
		}
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	if !rec.Flushed {
		t.Fatal("flush did not reach the real writer")
	}
}
