package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestModelCacheServesStaleWhileRevalidate covers the /v1/models endpoint:
// a cold miss fetches from the daemon and caches, later calls are served from
// cache without touching the daemon, kick() refreshes in the background, a
// failing refresh keeps the stale body instead of evicting it, and non-GET
// requests fall through to the generic proxy.
func TestModelCacheServesStaleWhileRevalidate(t *testing.T) {
	var hits int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" && r.Method == http.MethodGet {
			atomic.AddInt32(&hits, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer stub.Close()

	fallbackHits := int32(0)
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&fallbackHits, 1)
		w.WriteHeader(http.StatusTeapot)
	})
	mc := &modelCache{zkURL: stub.URL}
	served := httptest.NewServer(mc.handler(fallback))
	defer served.Close()

	get := func() *http.Response {
		t.Helper()
		resp, err := http.Get(served.URL + "/v1/models")
		if err != nil {
			t.Fatalf("GET /v1/models: %v", err)
		}
		return resp
	}

	// Cold miss: fetched from the daemon, body and content type preserved.
	resp := get()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cold call: status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("cold call: content type %q", ct)
	}
	buf := make([]byte, 64)
	n, _ := resp.Body.Read(buf)
	if string(buf[:n]) != `{"data":[{"id":"m1"}]}` {
		t.Fatalf("cold call: body %q", buf[:n])
	}
	resp.Body.Close()
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("cold call: %d daemon fetches, want 1", got)
	}

	// Warm hits: served from cache, the daemon is not touched again.
	for range 3 {
		resp := get()
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("warm call: status %d", resp.StatusCode)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("warm calls: %d daemon fetches, want 1 (cache not used)", got)
	}

	// A kick refreshes in the background.
	mc.kick()
	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&hits) < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("kick: %d daemon fetches, want 2", got)
	}

	// A failing refresh keeps the stale body instead of evicting it.
	stub.Close()
	mc.kick()
	time.Sleep(300 * time.Millisecond) // give the doomed fetch time to fail
	resp = get()
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stale serve: status %d, want the cached list", resp.StatusCode)
	}

	// Non-GET requests fall through to the generic proxy.
	req, _ := http.NewRequest(http.MethodPost, served.URL+"/v1/models", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/models: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("POST fell through with status %d, want the fallback's 418", resp.StatusCode)
	}
	if atomic.LoadInt32(&fallbackHits) != 1 {
		t.Fatal("POST did not reach the fallback handler")
	}
}
