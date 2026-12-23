// Package redistest gives tests a Redis server, and a relay in front of it
// that can fail in the ways a network does.
//
// The server comes from TEST_REDIS_URL. Without it a test is skipped locally,
// but fails in CI, so CI can never pass by skipping these tests. Tests share
// the server and keep apart by using a random customer ID each.
package redistest

import (
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"sync"
	"testing"
)

// URL returns the test server's URL.
func URL(t testing.TB) string {
	t.Helper()
	u := os.Getenv("TEST_REDIS_URL")
	if u == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_REDIS_URL is not set; CI must run the Redis tests")
		}
		t.Skip("TEST_REDIS_URL is not set; start Redis with `make up` or set it")
	}
	return u
}

// CustomerID returns a random UUID, so no other test uses the same Redis keys.
func CustomerID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Relay passes connections on to the test server until told to fail.
type Relay struct {
	URL string // connect here instead of to the server

	target string
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	cut    bool
	mute   bool
	lose   bool
}

// NewRelay starts a relay that is closed when the test ends.
func NewRelay(t testing.TB) *Relay {
	t.Helper()
	u, err := url.Parse(URL(t))
	if err != nil {
		t.Fatal("TEST_REDIS_URL is not a valid URL")
	}
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{target: u.Host, conns: map[net.Conn]struct{}{}}
	u.Host = l.Addr().String()
	r.URL = u.String()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go r.serve(c)
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		r.Cut()
	})
	return r
}

// Cut closes every connection and drops new ones, as if Redis were gone.
func (r *Relay) Cut() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cut = true
	for c := range r.conns {
		_ = c.Close()
	}
}

// Mute keeps passing commands to Redis but drops its replies, so commands run
// and the caller never learns it.
func (r *Relay) Mute() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mute = true
}

// LoseNextReply passes the next command on to Redis but closes the connection
// instead of returning the reply, as when Redis or the network fails right after
// the command ran. Later connections work.
func (r *Relay) LoseNextReply() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lose = true
}

// Restore passes everything through again. Redis kept its data meanwhile.
func (r *Relay) Restore() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cut, r.mute = false, false
}

func (r *Relay) serve(client net.Conn) {
	defer func() { _ = client.Close() }()
	if !r.track(client) {
		return
	}
	defer r.untrack(client)
	server, err := net.Dial("tcp", r.target) //nolint:noctx // a local connection, closed with the relay
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	if !r.track(server) {
		return
	}
	defer r.untrack(server)

	go func() {
		_, _ = io.Copy(server, client)
		_ = server.Close()
	}()
	buf := make([]byte, 32<<10)
	for {
		n, err := server.Read(buf)
		if err != nil {
			return
		}
		r.mu.Lock()
		mute, lose := r.mute, r.lose
		r.lose = false
		r.mu.Unlock()
		if lose {
			return // closes both connections
		}
		if mute {
			continue
		}
		if _, err := client.Write(buf[:n]); err != nil {
			return
		}
	}
}

func (r *Relay) track(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cut {
		return false
	}
	r.conns[c] = struct{}{}
	return true
}

func (r *Relay) untrack(c net.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.conns, c)
}
