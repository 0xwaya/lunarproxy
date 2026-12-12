package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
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
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]string{
					"message": "the zkapi daemon is unreachable: " + perr.Error(),
					"type":    "lunarproxy_upstream_unavailable",
				},
			})
		},
	}
	mux := http.NewServeMux()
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
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}, nil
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
