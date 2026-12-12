package main

// Request lifecycle reporting: even in default (non-verbose) mode lunarproxy
// prints the main stages of each inference request to stdout — receipt with a
// content preview, the rewrite stage when a rewriter is configured, progress
// ticks while the tunnel-bound inference runs, and response arrival. These
// are stage updates rather than debug detail, so they print in both modes.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// stillWaitingAfter is the interval between "Still waiting..." ticks. A
// variable so tests can shorten it.
var stillWaitingAfter = 30 * time.Second

// say prints one stage line to stdout.
func say(line string) { fmt.Println(line) }

// maxTeeBody is the largest request body lunarproxy buffers to preview; a
// larger POST is proxied untouched and stays unreported rather than risking a
// truncated tee.
const maxTeeBody = 8 << 20

// previewOf renders text for a one-line stage report: whitespace is
// normalized to single spaces, long text is truncated, and the total rune
// count is always shown.
func previewOf(text string) string {
	normalized := strings.Join(strings.Fields(text), " ")
	runes := []rune(normalized)
	if len(runes) == 0 {
		return "[empty]"
	}
	if len(runes) > 32 {
		return string(runes[:28]) + " .... [" + strconv.Itoa(len(runes)) + " chars]"
	}
	return normalized + " [" + strconv.Itoa(len(runes)) + " chars]"
}

// extractPromptPreview pulls the human-meaningful part of a request body: the
// last user message of a chat transcript, or the prompt of a completion
// request. Multimodal content arrays contribute their text parts. Empty when
// the body holds none of those (the caller then reports the byte count).
func extractPromptPreview(body []byte) string {
	var m struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Prompt json.RawMessage `json:"prompt"`
	}
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	for i := len(m.Messages) - 1; i >= 0; i-- {
		if m.Messages[i].Role == "user" {
			if text := contentText(m.Messages[i].Content); text != "" {
				return text
			}
		}
	}
	return contentText(m.Prompt)
}

// contentText renders a chat content field: a bare string, or an array of
// parts whose text entries are concatenated.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var texts []string
	for _, p := range parts {
		if p.Type == "text" {
			if txt := strings.TrimSpace(p.Text); txt != "" {
				texts = append(texts, txt)
			}
		}
	}
	return strings.Join(texts, " ")
}

// requestLifecycle reports the main stages of each POST under /v1: receipt
// with a preview and the destination (rewrite or remote model), "Still
// waiting..." ticks until the first response byte, and "Received response".
// GETs (the cached /v1/models included) are not reported.
func requestLifecycle(next http.Handler, hasRewriter bool, say func(string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.ContentLength > maxTeeBody {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		destination := "remote model"
		if hasRewriter {
			destination = "rewrite"
		}
		preview := "[" + strconv.Itoa(len(body)) + " bytes]"
		if text := extractPromptPreview(body); text != "" {
			preview = previewOf(text)
		}
		say(fmt.Sprintf("Request received: %q. Sending to %s", preview, destination))
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))

		start := time.Now()
		var reportOnce sync.Once
		received := func() { reportOnce.Do(func() { say("Received response") }) }
		firstResp := make(chan struct{})
		done := make(chan struct{})
		go func() {
			ticker := time.NewTicker(stillWaitingAfter)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-firstResp:
					return
				case <-ticker.C:
					say(fmt.Sprintf("Still waiting... %ds", int(time.Since(start).Seconds())))
				}
			}
		}()
		lw := &firstWriteWriter{ResponseWriter: w, onFirst: func() {
			select {
			case <-firstResp:
			default:
				close(firstResp)
			}
			received()
		}}
		next.ServeHTTP(lw, r)
		close(done)
		received() // a bodyless response (e.g. 204) still reports the stage
	})
}

// firstWriteWriter fires onFirst when the first response body byte is
// written — headers alone do not count, so a slow non-streaming completion is
// reported when its content actually arrives. Embedding keeps the writer's
// optional interfaces (Flush for SSE, Hijack) intact.
type firstWriteWriter struct {
	http.ResponseWriter
	onFirst func()
	wrote   bool
}

func (w *firstWriteWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.wrote = true
		w.onFirst()
	}
	return w.ResponseWriter.Write(p)
}

// rewriterProxy sits between the zkapi daemon and the real rewriter endpoint:
// lunarproxy hands the daemon its own loopback address as --rewriter-url, so
// every rewrite call passes through here. That makes the rewritten prompt
// observable for the stage report while the real rewriter still does all the
// work; responses are forwarded byte-for-byte.
type rewriterProxy struct {
	target string
	say    func(string)
	ln     net.Listener
}

// newRewriterProxy starts the passthrough on a free loopback port. The target
// may be a base URL or a full /chat/completions endpoint; both end up
// forwarding to the same place once the daemon appends its own path.
func newRewriterProxy(target string, say func(string)) (*rewriterProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	target = strings.TrimRight(strings.TrimRight(target, "/"), "/")
	target = strings.TrimSuffix(target, "/chat/completions")
	rp := &rewriterProxy{target: target, say: say, ln: ln}
	go func() { _ = http.Serve(ln, rp) }()
	return rp, nil
}

// Addr is the loopback address the daemon should call for rewrites.
func (rp *rewriterProxy) Addr() string { return rp.ln.Addr().String() }

// Close stops the listener.
func (rp *rewriterProxy) Close() { _ = rp.ln.Close() }

func (rp *rewriterProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		http.Error(w, "rewriter proxy: read body: "+err.Error(), http.StatusBadGateway)
		return
	}
	up, err := http.NewRequestWithContext(r.Context(), r.Method, rp.target+r.URL.Path, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "rewriter proxy: "+err.Error(), http.StatusBadGateway)
		return
	}
	up.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	if auth := r.Header.Get("Authorization"); auth != "" {
		up.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(up)
	if err != nil {
		rp.say(fmt.Sprintf("Rewrite call failed: %v", err))
		http.Error(w, "rewriter proxy: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		rp.say(fmt.Sprintf("Rewrite call failed while reading: %v", err))
		http.Error(w, "rewriter proxy: read response: "+err.Error(), http.StatusBadGateway)
		return
	}
	switch {
	case resp.StatusCode/100 != 2:
		rp.say(fmt.Sprintf("Rewrite call failed: HTTP %d", resp.StatusCode))
	default:
		if content := chatChoiceContent(respBody); content != "" {
			rp.say(fmt.Sprintf("Rewrote: %q. Sending to remote model", previewOf(content)))
		} else {
			rp.say("Rewrote: [response carried no content]. Sending to remote model")
		}
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

// chatChoiceContent extracts the first choice's message content from a chat
// completions response — the rewritten prompt the rewriter produced.
func chatChoiceContent(body []byte) string {
	var c struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &c) != nil || len(c.Choices) == 0 {
		return ""
	}
	return c.Choices[0].Message.Content
}

// ensure rewriterProxy is an http.Handler.
var _ http.Handler = (*rewriterProxy)(nil)

// serveRewriterPassthrough wires the rewriter passthrough into the daemon's
// relay arguments: the daemon gets lunarproxy's loopback address instead of
// the real endpoint. Returns whether a rewriter is configured.
func serveRewriterPassthrough(cfg *Config, relayArgs []string) ([]string, bool, error) {
	if cfg.RewriterURL == "" {
		return relayArgs, false, nil
	}
	rpw, err := newRewriterProxy(cfg.RewriterURL, say)
	if err != nil {
		return relayArgs, false, fmt.Errorf("rewriter passthrough: %w", err)
	}
	relayArgs = append(relayArgs, "--rewriter-url", "http://"+rpw.Addr())
	if cfg.RewriterModel != "" {
		relayArgs = append(relayArgs, "--rewriter-model", cfg.RewriterModel)
	}
	return relayArgs, true, nil
}
