package prom

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOversizedResponseIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[],"pad":"`))
		chunk := []byte(strings.Repeat("a", 1<<20))
		for range MaxResponseBytes/(1<<20) + 2 { // streamed, no Content-Length
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	q, err := New(srv.URL, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_, err = q.RangeSeries(context.Background(), "up", now.Add(-time.Hour), now, time.Minute)
	if err == nil || !strings.Contains(err.Error(), ErrResponseTooLarge.Error()) {
		t.Fatalf("err = %v, want the size-limit error", err)
	}
}

func TestRedirectToDisallowedHostIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer other.Close()
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/-/ready", http.StatusTemporaryRedirect)
	}))
	defer allowed.Close()
	list, err := ParseAllowlist(allowed.URL)
	if err != nil {
		t.Fatal(err)
	}
	q, err := NewWithAllowlist(allowed.URL, 5*time.Second, list)
	if err != nil {
		t.Fatal(err)
	}
	err = q.Ready(context.Background())
	if err == nil || !errors.Is(err, ErrURLNotAllowed) && !strings.Contains(err.Error(), ErrURLNotAllowed.Error()) {
		t.Fatalf("err = %v, want ErrURLNotAllowed", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("redirect target was contacted %d times", hits.Load())
	}
}
