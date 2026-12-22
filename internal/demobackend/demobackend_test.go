package demobackend

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func send(t *testing.T, srv *httptest.Server, method, path, requestID, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if requestID != "" {
		req.Header.Set(RequestIDHeader, requestID)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(b)
}

func fetchReceived(t *testing.T, srv *httptest.Server) Received {
	t.Helper()
	code, body := send(t, srv, http.MethodGet, "/received", "", "")
	if code != http.StatusOK {
		t.Fatalf("GET /received = %d, want 200", code)
	}
	var r Received
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("decode /received: %v\n%s", err, body)
	}
	return r
}

func TestRootReturnsNameAndRecordsID(t *testing.T) {
	srv := httptest.NewServer(New("backend1").Handler())
	defer srv.Close()

	code, body := send(t, srv, http.MethodPost, "/any/path?x=1", "req-1", `{"hello":"world"}`)
	if code != http.StatusOK || body != "backend1\n" {
		t.Fatalf("POST = %d %q, want 200 %q", code, body, "backend1\n")
	}
	r := fetchReceived(t, srv)
	if r.Backend != "backend1" || r.Requests["req-1"] != 1 || len(r.Requests) != 1 {
		t.Fatalf("received = %+v, want backend1 with req-1 once", r)
	}
}

func TestDuplicatesAndMissingIDsAreCounted(t *testing.T) {
	srv := httptest.NewServer(New("b").Handler())
	defer srv.Close()

	send(t, srv, http.MethodGet, "/", "dup", "")
	send(t, srv, http.MethodGet, "/", "dup", "")
	send(t, srv, http.MethodGet, "/", "", "")

	r := fetchReceived(t, srv)
	if r.Requests["dup"] != 2 {
		t.Errorf("dup count = %d, want 2", r.Requests["dup"])
	}
	if r.WithoutID != 1 {
		t.Errorf("without_id = %d, want 1", r.WithoutID)
	}
}

func TestControlEndpointsAreNotRecorded(t *testing.T) {
	srv := httptest.NewServer(New("b").Handler())
	defer srv.Close()

	code, body := send(t, srv, http.MethodGet, "/healthz", "h", "")
	if code != http.StatusOK || body != "ok\n" {
		t.Fatalf("GET /healthz = %d %q, want 200 ok", code, body)
	}
	fetchReceived(t, srv)
	r := fetchReceived(t, srv)
	if len(r.Requests) != 0 || r.WithoutID != 0 {
		t.Fatalf("control requests were recorded: %+v", r)
	}
}

func TestReset(t *testing.T) {
	srv := httptest.NewServer(New("b").Handler())
	defer srv.Close()

	send(t, srv, http.MethodGet, "/", "a", "")
	send(t, srv, http.MethodGet, "/", "", "")
	if code, _ := send(t, srv, http.MethodDelete, "/received", "", ""); code != http.StatusNoContent {
		t.Fatalf("DELETE /received = %d, want 204", code)
	}
	r := fetchReceived(t, srv)
	if len(r.Requests) != 0 || r.WithoutID != 0 {
		t.Fatalf("after reset: %+v, want empty", r)
	}
}

func TestSnapshotIsACopy(t *testing.T) {
	b := New("b")
	b.record("x")
	snap := b.Snapshot()
	snap.Requests["x"] = 99
	if got := b.Snapshot().Requests["x"]; got != 1 {
		t.Fatalf("changing a snapshot changed the record: x = %d", got)
	}
}

func TestConcurrentRequests(t *testing.T) {
	srv := httptest.NewServer(New("b").Handler())
	defer srv.Close()

	const workers, perWorker = 20, 25
	var wg sync.WaitGroup
	errs := make(chan error, workers*perWorker)
	for w := range workers {
		wg.Go(func() {
			for i := range perWorker {
				// Every ID is sent twice, from different goroutines.
				id := fmt.Sprintf("id-%d-%d", w%(workers/2), i)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/", nil)
				if err != nil {
					errs <- err
					return
				}
				req.Header.Set(RequestIDHeader, id)
				resp, err := srv.Client().Do(req)
				if err != nil {
					errs <- err
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("request failed: %v", err)
	}

	r := fetchReceived(t, srv)
	if want := workers / 2 * perWorker; len(r.Requests) != want {
		t.Fatalf("distinct IDs = %d, want %d", len(r.Requests), want)
	}
	for id, n := range r.Requests {
		if n != 2 {
			t.Fatalf("%s arrived %d times, want 2", id, n)
		}
	}
}

func TestSleepDelaysResponse(t *testing.T) {
	srv := httptest.NewServer(New("b").Handler())
	defer srv.Close()

	// Real time is the point here: this option exists to make a backend slow.
	// 50 ms keeps the test fast while still being measurable.
	start := time.Now()
	code, body := send(t, srv, http.MethodGet, "/?sleep=50ms", "slow", "")
	if code != http.StatusOK || body != "b\n" {
		t.Fatalf("GET = %d %q, want 200 b", code, body)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Fatalf("returned after %s, want at least 50ms", elapsed)
	}
}

func TestSleepRejectsBadValues(t *testing.T) {
	srv := httptest.NewServer(New("b").Handler())
	defer srv.Close()

	for _, v := range []string{"soon", "-1s", "2h"} {
		if code, _ := send(t, srv, http.MethodGet, "/?sleep="+v, "", ""); code != http.StatusBadRequest {
			t.Errorf("sleep=%s: status %d, want 400", v, code)
		}
	}
}
