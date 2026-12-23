package stack

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestCallsAreTriedAgain(t *testing.T) {
	var calls atomic.Int64
	var working atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 { // stall, like Docker does
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		if !working.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, "7")
	}))
	defer srv.Close()
	client := controlClient()
	client.Timeout = 200 * time.Millisecond
	s := &Stack{http: client}

	working.Store(true)
	var got int
	if err := s.Get(t.Context(), srv.URL, &got); err != nil || got != 7 || calls.Load() != 2 {
		t.Fatalf("got %d, %v after %d calls", got, err, calls.Load())
	}
	working.Store(false)
	calls.Store(1)
	if err := s.Get(t.Context(), srv.URL, &got); err == nil || calls.Load() != 1+callTries {
		t.Fatalf("got %v after %d calls, want an error after %d", err, calls.Load()-1, callTries)
	}
}

func TestParseHandled(t *testing.T) {
	got := parseHandled(`{"msg":"serving","usage_source":"S1"}
{"msg":"request","request_id":"a","status":200}
{"msg":"request","request_i
{"msg":"serving","usage_source":"S2"}
{"msg":"request","request_id":"b","status":499}
`)
	if len(got) != 2 || got["a"] != "S1" || got["b"] != "S2" {
		t.Fatalf("got %v", got)
	}
}
