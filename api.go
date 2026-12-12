package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// serveAPI runs lunarproxy's OpenAI-compatible API: everything under /v1 is
// reverse-proxied to the zkapi daemon (streaming preserved); /healthz reports
// component state. It blocks until the returned stop function is called.
func serveAPI(listen, zkAddr, apiKey string) (func(), error) {
	target, err := url.Parse("http://" + zkAddr)
	if err != nil {
		return nil, err
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// The zkapi daemon accepts only requests whose Host matches its
			// listen address (its local-connection check).
			pr.Out.Host = target.Host
		},
		FlushInterval: -1, // stream SSE chunks immediately
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, perr error) {
			upstreamError(w, perr.Error())
		},
	}
	mux := http.NewServeMux()
	// /v1/models is served stale-while-revalidate from a cache warmed at
	// startup: the daemon's own list fetch runs through the transport tunnel
	// and can take tens of seconds — too slow, and too fragile, to sit in
	// front of a client's first call. Everything else under /v1 is proxied.
	mc := &modelCache{zkURL: target.String()}
	mux.Handle("/v1/models", withAuth(mc.handler(rp), apiKey))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		state := map[string]any{
			"lunarproxy": "ok",
			"zkapi":      boolState(tcpReachable(zkAddr)),
		}
		if cfg, _, cerr := loadConfig(); cerr == nil && cfg.Transport == "shadenet" {
			state["transport"] = map[string]any{"kind": "shadenet", "reachable": tcpReachable(cfg.ShadenetAddr)}
		} else if cerr == nil && cfg.Transport == "tor" {
			state["transport"] = map[string]any{"kind": "tor", "reachable": tcpReachable(cfg.TorAddr)}
		} else if cerr == nil {
			state["transport"] = map[string]any{"kind": cfg.Transport}
		}
		_ = json.NewEncoder(w).Encode(state)
	})
	mux.Handle("/v1/", withAuth(rp, apiKey))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found; the API is under /v1"})
	})

	server := &http.Server{
		Addr:              listen,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", listen, err)
	}
	go func() { _ = server.Serve(listener) }()
	mc.kick() // warm the models cache; the daemon is ready by the time serveAPI runs
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}, nil
}

// upstreamError writes the proxy's standard 502 JSON shape.
func upstreamError(w http.ResponseWriter, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"message": "the zkapi daemon is unreachable: " + detail,
			"type":    "lunarproxy_upstream_unavailable",
		},
	})
}

const (
	// modelCacheTTL is how old the cached /v1/models body may get before a
	// background refresh is kicked. Model lists change rarely.
	modelCacheTTL = 10 * time.Minute
	// modelFetchTimeout bounds one fetch of the model list through the tunnel.
	modelFetchTimeout = 5 * time.Minute
	// modelMaxBytes caps a cached body; the real list is tens of KB.
	modelMaxBytes = 16 << 20
)

// modelCache serves /v1/models stale-while-revalidate: clients get the last
// good body immediately, a background refresh keeps it current, and the very
// first call — before any cache exists — fetches synchronously from the
// daemon so the first client still gets the real list. A failed refresh never
// evicts the cached body: a stale list beats a 502, and the next kick tries
// again (including while the daemon restarts).
type modelCache struct {
	zkURL string // the daemon's base URL, e.g. http://127.0.0.1:8787

	mu        sync.Mutex
	body      []byte
	ctype     string
	fetchedAt time.Time
	fetching  int32 // atomic: at most one in-flight fetch at a time
}

// handler returns the /v1/models endpoint; anything that is not a plain list
// read falls through to fallback (the generic reverse proxy).
func (mc *modelCache) handler(fallback http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			fallback.ServeHTTP(w, r)
			return
		}
		mc.mu.Lock()
		body, ctype, at := mc.body, mc.ctype, mc.fetchedAt
		mc.mu.Unlock()
		if body == nil {
			// Cold cache: fetch synchronously so this client still gets the
			// real list, then cache it for everyone else.
			b, ct, err := mc.fetch(r.Context())
			if err != nil {
				if verbose {
					fmt.Println("lunarproxy: /v1/models cold fetch failed:", err)
				}
				upstreamError(w, err.Error())
				return
			}
			body, ctype = b, ct
			mc.mu.Lock()
			mc.body, mc.ctype, mc.fetchedAt = body, ctype, time.Now()
			mc.mu.Unlock()
		} else if time.Since(at) >= modelCacheTTL {
			mc.kick()
		}
		w.Header().Set("Content-Type", ctype)
		_, _ = w.Write(body)
	})
}

// kick starts at most one background refresh; failures keep the current body.
func (mc *modelCache) kick() {
	if !atomic.CompareAndSwapInt32(&mc.fetching, 0, 1) {
		return
	}
	go func() {
		defer atomic.StoreInt32(&mc.fetching, 0)
		body, ctype, err := mc.fetch(context.Background())
		if err != nil {
			if verbose {
				fmt.Println("lunarproxy: /v1/models refresh failed:", err)
			}
			return
		}
		mc.mu.Lock()
		mc.body, mc.ctype, mc.fetchedAt = body, ctype, time.Now()
		mc.mu.Unlock()
	}()
}

// fetch reads the daemon's model list, bounded by ctx and modelFetchTimeout.
func (mc *modelCache) fetch(ctx context.Context) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, modelFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mc.zkURL+"/v1/models", nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("daemon returned %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, modelMaxBytes))
	if err != nil {
		return nil, "", err
	}
	ctype := resp.Header.Get("Content-Type")
	if ctype == "" {
		ctype = "application/json"
	}
	return body, ctype, nil
}

func withAuth(next http.Handler, apiKey string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if apiKey != "" {
			token := r.Header.Get("Authorization")
			const prefix = "Bearer "
			if token == "" || token[:len(prefix)] != prefix || token[len(prefix):] != apiKey {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid or missing API key"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func boolState(ok bool) string {
	if ok {
		return "reachable"
	}
	return "down"
}
