// Package demobackend is a small HTTP server that stands in for a real API. It
// records the request ID of everything it receives, so a test can compare what
// backends actually got with what the gateway billed.
package demobackend

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"sync"
	"time"
)

// RequestIDHeader is the header the gateway forwards on every request.
const RequestIDHeader = "X-Request-ID"

// MaxSleep caps the ?sleep= delay, so a typo cannot tie up a connection for hours.
const MaxSleep = time.Minute

// Backend counts received requests by request ID. It is safe for concurrent use.
type Backend struct {
	name string

	mu        sync.Mutex
	received  map[string]int
	withoutID int
}

// New returns a backend that reports name in its responses.
func New(name string) *Backend {
	return &Backend{name: name, received: map[string]int{}}
}

// Received is the record returned by GET /received.
type Received struct {
	Backend string `json:"backend"`
	// Requests maps request ID to how many times it arrived. A count above 1
	// means the request was delivered more than once.
	Requests map[string]int `json:"requests"`
	// WithoutID counts requests that had no request ID header.
	WithoutID int `json:"without_id"`
}

// Handler serves:
//   - GET /healthz: 200 while the process runs
//   - GET /received: the record of request IDs, as JSON
//   - DELETE /received: clears the record
//   - anything else: records the request and returns the backend's name; with
//     ?sleep=<duration> it waits that long first, to stand in for a slow API
func (b *Backend) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /received", b.serveReceived)
	mux.HandleFunc("DELETE /received", b.serveReset)
	mux.HandleFunc("/", b.serveRequest)
	return mux
}

func (b *Backend) serveRequest(w http.ResponseWriter, r *http.Request) {
	// Record on arrival, before the body is read: the request reached this
	// backend even if the client goes away halfway through the body.
	b.record(r.Header.Get(RequestIDHeader))

	// Read the body so a client sending one sees a normal response rather than a
	// reset connection. The server's read timeout bounds how long this takes.
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		http.Error(w, "reading request body failed", http.StatusBadRequest)
		return
	}

	if v := r.URL.Query().Get("sleep"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 || d > MaxSleep {
			http.Error(w, fmt.Sprintf("sleep must be a duration from 0 to %s", MaxSleep), http.StatusBadRequest)
			return
		}
		// Stop early if the caller gives up, so a slow request does not hold
		// the server open during shutdown longer than needed.
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-r.Context().Done():
			return
		}
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprintln(w, b.name)
}

func (b *Backend) serveReceived(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	// An encode error means the client went away after headers were sent;
	// there is nothing useful left to do with it.
	_ = json.NewEncoder(w).Encode(b.Snapshot())
}

func (b *Backend) serveReset(w http.ResponseWriter, _ *http.Request) {
	b.mu.Lock()
	b.received = map[string]int{}
	b.withoutID = 0
	b.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (b *Backend) record(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if id == "" {
		b.withoutID++
		return
	}
	b.received[id]++
}

// Snapshot returns a copy of the record.
func (b *Backend) Snapshot() Received {
	b.mu.Lock()
	defer b.mu.Unlock()
	return Received{Backend: b.name, Requests: maps.Clone(b.received), WithoutID: b.withoutID}
}
