package main

// Request lifecycle reporting: even in default (non-verbose) mode lunarproxy
// prints the main stages of each inference request to stdout — receipt with a
// content preview, the rewrite stage when a rewriter is configured, progress
// ticks while the tunnel-bound inference runs, and response arrival. These
// are stage updates rather than debug detail, so they print in both modes.

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// stillWaitingAfter is the interval between "Still waiting..." ticks. A
// variable so tests can shorten it.
var stillWaitingAfter = 30 * time.Second

// SSE keep-alive: clients with body timeouts (undici's bodyTimeout and kin)
// kill a stream that goes silent while the daemon prepares access or the
// model thinks. A comment line is invisible to every SSE parser, so whenever
// a streaming response goes quiet for sseKeepAliveAfter, lunarproxy injects
// one to keep the client alive. Variables so tests can shorten them.
var (
	sseKeepAliveAfter = 15 * time.Second
	sseKeepAliveCheck = 2 * time.Second
)

const sseKeepAliveComment = ": keep-alive\n\n"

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
		go lw.keepAliveWatchdog(done)
		next.ServeHTTP(lw, r)
		lw.mu.Lock()
		lw.finished = true
		lw.mu.Unlock()
		close(done)
		received() // a bodyless response (e.g. 204) still reports the stage
	})
}

// firstWriteWriter fires onFirst when the first response body byte is
// written — headers alone do not count, so a slow non-streaming completion is
// reported when its content actually arrives. It also tracks the response's
// content type and last-write time so the keep-alive watchdog can inject an
// SSE comment when a stream goes silent; all writes and injections are
// serialized by mu.
type firstWriteWriter struct {
	http.ResponseWriter
	onFirst     func()
	mu          sync.Mutex
	wrote       bool
	headersSent bool
	sse         bool
	last        time.Time
	finished    bool
}

// mark records that the response has started and refreshes the idle
// timestamp. Callers hold mu.
func (w *firstWriteWriter) mark() {
	if !w.headersSent {
		w.headersSent = true
		w.sse = strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "text/event-stream")
	}
	w.last = time.Now()
}

func (w *firstWriteWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.wrote = true
		w.onFirst()
	}
	w.mu.Lock()
	n, err := w.ResponseWriter.Write(p)
	w.mark()
	w.mu.Unlock()
	return n, err
}

func (w *firstWriteWriter) WriteHeader(code int) {
	w.mu.Lock()
	w.ResponseWriter.WriteHeader(code)
	w.mark()
	w.mu.Unlock()
}

// Flush forwards to the underlying writer when it supports flushing. This
// must be an explicit method: embedding an http.ResponseWriter interface
// promotes only the interface's own methods, so the wrapper would not
// implement http.Flusher, the reverse proxy's ResponseController would not
// see a flusher, and every SSE stream would buffer until completion.
func (w *firstWriteWriter) Flush() {
	w.mu.Lock()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	w.mu.Unlock()
}

// keepAliveWatchdog injects SSE comment lines while the stream is quiet. It
// never touches onFirst: "Received response" stays the daemon's first byte,
// not a heartbeat. Injection stops once the handler chain has returned.
func (w *firstWriteWriter) keepAliveWatchdog(done <-chan struct{}) {
	ticker := time.NewTicker(sseKeepAliveCheck)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			w.mu.Lock()
			if !w.finished && w.headersSent && w.sse && time.Since(w.last) >= sseKeepAliveAfter {
				_, _ = w.ResponseWriter.Write([]byte(sseKeepAliveComment))
				if f, ok := w.ResponseWriter.(http.Flusher); ok {
					f.Flush()
				}
				w.last = time.Now()
			}
			w.mu.Unlock()
		}
	}
}

// rewriterProxy sits between the zkapi daemon and the real rewriter endpoint:
// lunarproxy hands the daemon its own loopback address as --rewriter-url, so
// every rewrite call passes through here. That makes the rewritten prompt
// observable for the stage report while the real rewriter still does all the
// work; responses are forwarded byte-for-byte.
type rewriterProxy struct {
	endpoint string // the real rewriter's chat-completions endpoint
	say      func(string)
	ln       net.Listener
	client   *http.Client
}

// rewriterEndpoint resolves a configured rewriter URL to its chat-completions
// endpoint using exactly the rules the zkapi daemon's rewriter applies, so
// the passthrough forwards to the same place the daemon would have called
// directly: a URL already ending in /chat/completions is used as-is, a URL
// without a path gains /v1 (http://host:8012 -> http://host:8012/v1/
// chat/completions), and a URL with any other path keeps it.
func rewriterEndpoint(rawURL string) string {
	endpoint := strings.TrimRight(rawURL, "/")
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		u, _ := url.Parse(endpoint)
		if u.Path == "" {
			endpoint += "/v1"
		}
		endpoint += "/chat/completions"
	}
	return endpoint
}

// newRewriterProxy starts the passthrough on a free loopback port. The daemon
// is handed this address (no path) and calls /v1/chat/completions on it; the
// passthrough forwards to the endpoint resolved from the configured URL.
func newRewriterProxy(rawURL string, say func(string)) (*rewriterProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	rp := &rewriterProxy{endpoint: rewriterEndpoint(rawURL), say: say, ln: ln, client: directRewriterClient()}
	go func() { _ = http.Serve(ln, rp) }()
	return rp, nil
}

// directRewriterClient mirrors the daemon's own rewriter transport: direct,
// cookie-free, environment-proxy-free, no redirects, same timeouts. The
// passthrough must not add proxy handling the daemon deliberately excludes
// (http.DefaultClient would honour HTTP_PROXY/ALL_PROXY from lunarproxy's
// environment and could not reach a loopback rewriter through it).
func directRewriterClient() *http.Client {
	tr := &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  90 * time.Second,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 64 << 10,
	}
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// forwardSkipHeaders are response headers the passthrough must not copy:
// hop-by-hop headers plus the framing headers Go's server manages itself.
// Copying upstream Transfer-Encoding or Content-Length (or a gzip
// Content-Encoding whose body the transport already decoded) can corrupt the
// response the daemon then has to parse.
var forwardSkipHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
	"Content-Length":      true,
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
	up, err := http.NewRequestWithContext(r.Context(), r.Method, rp.endpoint, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "rewriter proxy: "+err.Error(), http.StatusBadGateway)
		return
	}
	up.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	if auth := r.Header.Get("Authorization"); auth != "" {
		up.Header.Set("Authorization", auth)
	}
	resp, err := rp.client.Do(up)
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
			rp.say(fmt.Sprintf("Rewrote: %q. Sending to remote model", previewOf(rewriterContentPreview(content))))
		} else {
			rp.say("Rewrote: [response carried no content]. Sending to remote model")
		}
	}
	for k, vs := range resp.Header {
		if forwardSkipHeaders[k] {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

// rewriterContentPreview unwraps the rewriter's response contract — a JSON
// {"texts":[...]} envelope inside the message content — so the stage line
// shows the rewritten prompt rather than the envelope.
func rewriterContentPreview(content string) string {
	var t struct {
		Texts []string `json:"texts"`
	}
	if json.Unmarshal([]byte(content), &t) == nil && len(t.Texts) > 0 {
		return strings.Join(t.Texts, " ")
	}
	return content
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
		// Clear any rewriter setting left in the profile — notably a
		// passthrough address from a previous lunarproxy run, which is dead
		// now — so the daemon does not keep rewriting through it. An empty
		// --rewriter-url is rejected by the daemon's config command;
		// --clear-rewriter is the supported way to disable.
		return append(relayArgs, "--clear-rewriter"), false, nil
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
