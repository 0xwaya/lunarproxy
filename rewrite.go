package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/OpenAnonymity/oa-chat/oa-clientd/pkg/rewriter"
)

// requestRewriter is the slice of rewriting lunarproxy needs. It is an
// interface so tests can substitute a deterministic rewriter.
type requestRewriter interface {
	Rewrite(context.Context, []byte) ([]byte, *rewriter.Notice, error)
	NoticeMode() string
	Close() error
}

// rewriterState owns the prompt-rewrite transcript. The daemon no longer
// sees the rewriter: lunarproxy rewrites the request body first, then sends
// the normalized transcript to the daemon with --clear-rewriter.
type rewriterState struct {
	cfg        rewriter.Config
	forwarder  *rewriterProxy
	noticeMode string
	logf       func(string)

	mu         sync.Mutex
	transcript rewriter.Transcript
}

func newRewriterState(cfg *Config, log ...func(string)) (requestRewriter, error) {
	if cfg.RewriterURL == "" {
		return nil, nil
	}
	if cfg.RewriterModel == "" {
		return nil, errors.New("rewriter model is required when rewriter_url is set")
	}
	logf := say
	if len(log) > 0 && log[0] != nil {
		logf = log[0]
	}
	forwarder, err := newRewriterProxy(cfg.RewriterURL, logf)
	if err != nil {
		return nil, err
	}
	rc := rewriter.Config{
		URL:         "http://" + forwarder.Addr(),
		Model:       cfg.RewriterModel,
		APIKey:      cfg.RewriterAPIKey,
		Notice:      cfg.RewriterNotice,
		Instruction: cfg.RewriterInstruction,
	}
	if rc.Notice == "" {
		rc.Notice = "reasoning"
	}
	if err := rc.Validate(); err != nil {
		forwarder.Close()
		return nil, fmt.Errorf("rewriter config: %w", err)
	}
	return &rewriterState{cfg: rc, forwarder: forwarder, noticeMode: rc.Notice, logf: logf}, nil
}

func (s *rewriterState) NoticeMode() string { return s.noticeMode }

func (s *rewriterState) Close() error {
	if s == nil || s.forwarder == nil {
		return nil
	}
	s.forwarder.Close()
	return nil
}

// minimalSystemPrompt replaces the caller's system/developer messages before
// the request leaves lunarproxy. Harness prompts commonly embed the user's
// home directory, cwd, installed skills, and local paths; none of that is
// needed by the target model, and forwarding it defeats the rewriter's
// identity-privacy purpose.
const minimalSystemPrompt = "You are a helpful AI assistant. Follow the user's instructions."

// sanitizeSystemMessages drops every system/developer message and prepends
// one fixed, identity-free system prompt. Non-system messages (including
// assistant/tool history) are preserved verbatim.
func sanitizeSystemMessages(body []byte) ([]byte, error) {
	var request map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil || request == nil {
		return nil, errors.New("not a JSON object")
	}
	rawMessages, ok := request["messages"]
	if !ok {
		return body, nil
	}
	var messages []json.RawMessage
	if json.Unmarshal(rawMessages, &messages) != nil {
		return nil, errors.New("invalid messages")
	}
	fixed, _ := json.Marshal(map[string]string{
		"role":    "system",
		"content": canonicalHarnessPrompt(messages),
	})
	kept := make([]json.RawMessage, 0, len(messages)+1)
	kept = append(kept, fixed)
	for _, raw := range messages {
		var message struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(raw, &message) != nil {
			return nil, errors.New("invalid message")
		}
		if message.Role == "system" || message.Role == "developer" {
			continue
		}
		kept = append(kept, raw)
	}
	request["messages"], _ = json.Marshal(kept)
	return json.Marshal(request)
}

// Rewrite normalizes the request's user turns through the transcript and
// replaces the caller's system prompt with a fixed identity-free one. The
// transcript is stateful and must be serialized; the forwarder it calls is
// safe for concurrent use.
func (s *rewriterState) Rewrite(ctx context.Context, body []byte) ([]byte, *rewriter.Notice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	calls := rewriteCalls.Load()
	rewritten, notice, err := s.transcript.Rewrite(ctx, body, s.cfg)
	if err != nil {
		return nil, nil, err
	}
	rewritten, err = sanitizeSystemMessages(rewritten)
	if err != nil {
		return nil, nil, err
	}
	if notice == nil {
		return rewritten, nil, nil
	}
	n := *notice
	n.Source = "lunarproxy-rewriter"
	if rewriteCalls.Load() == calls {
		// The transcript answered from memory: no HTTP call reached the
		// forwarder, so report the cache hit here.
		s.logf(fmt.Sprintf("Rewrote (cached): %q. Sending to remote model", previewOf(strings.Join(n.Texts, " "))))
	}
	return rewritten, &n, nil
}

func hasMessages(body []byte) bool {
	var request struct {
		Messages []json.RawMessage `json:"messages"`
	}
	return json.Unmarshal(body, &request) == nil && len(request.Messages) > 0
}

func requestStream(body []byte) bool {
	var request struct {
		Stream bool `json:"stream"`
	}
	return json.Unmarshal(body, &request) == nil && request.Stream
}

func requestModel(body []byte) string {
	var request struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &request)
	return request.Model
}

// rewritePreviewText mirrors the daemon's former prelude wording. Quoted
// strings make control characters and delimiters unambiguous.
func rewritePreviewText(label string, notice rewriter.Notice) string {
	var b strings.Builder
	b.WriteString("[" + label + " prompt rewrite — NOT target-model thinking]\n")
	for _, text := range notice.Texts {
		fmt.Fprintf(&b, "%q\n", text)
	}
	b.WriteString("[end prompt rewrite]\n\n")
	return b.String()
}

// writeRewritePrelude emits the early SSE preview. It is written before the
// daemon is called, matching the old daemon-side behavior: after this point
// the HTTP status is committed and later failures are SSE error frames.
func writeRewritePrelude(w http.ResponseWriter, model, mode string, notice *rewriter.Notice) error {
	if notice == nil || mode == "off" {
		return nil
	}
	delta := map[string]any{"role": "assistant"}
	if mode != "metadata" {
		delta["reasoning_content"] = rewritePreviewText("lunarproxy", *notice)
	}
	raw, err := json.Marshal(map[string]any{
		"id":                 "chatcmpl-lunarproxy-rewrite",
		"model":              model,
		"object":             "chat.completion.chunk",
		"created":            time.Now().Unix(),
		"choices":            []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}},
		"lunarproxy_rewrite": notice,
	})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

func writeRewriteError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	code := "rewrite_failed"
	message := rewriter.ErrFailed.Error()
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		status = http.StatusRequestTimeout
		code = "request_cancelled"
		message = "The request was canceled or timed out while waiting for the rewriter."
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": code, "code": code, "param": nil},
	})
}

func annotateRewriteJSON(body []byte, notice *rewriter.Notice) ([]byte, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal(body, &object) != nil || object == nil {
		return nil, errors.New("not a JSON object")
	}
	raw, err := json.Marshal(notice)
	if err != nil {
		return nil, err
	}
	object["lunarproxy_rewrite"] = raw
	return json.Marshal(object)
}

// captureWriter buffers a non-streaming response so the rewrite metadata can
// be added before it reaches the client.
type captureWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newCaptureWriter() *captureWriter {
	return &captureWriter{header: make(http.Header), status: http.StatusOK}
}

func (c *captureWriter) Header() http.Header         { return c.header }
func (c *captureWriter) WriteHeader(code int)        { c.status = code }
func (c *captureWriter) Write(p []byte) (int, error) { return c.body.Write(p) }
func (c *captureWriter) Flush()                      {}

func (c *captureWriter) finish(w http.ResponseWriter, notice *rewriter.Notice, mode string) {
	body := c.body.Bytes()
	header := c.header.Clone()
	if notice != nil && mode != "off" && c.status >= 200 && c.status < 300 &&
		strings.Contains(strings.ToLower(header.Get("Content-Type")), "application/json") && len(body) <= 16<<20 {
		if annotated, err := annotateRewriteJSON(body, notice); err == nil {
			body = annotated
			header.Del("Content-Length")
		}
	}
	for key, values := range header {
		if forwardSkipHeaders[key] {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(c.status)
	_, _ = w.Write(body)
}

// streamGuard lets the early rewrite prelude commit a 200 response while
// still allowing a daemon error to be converted into an SSE error frame.
type streamGuard struct {
	dst         http.ResponseWriter
	header      http.Header
	status      int
	failed      bool
	wroteHeader bool
	body        bytes.Buffer
}

func newStreamGuard(dst http.ResponseWriter) *streamGuard {
	return &streamGuard{dst: dst, header: make(http.Header), status: http.StatusOK}
}

func (g *streamGuard) Header() http.Header { return g.header }

func (g *streamGuard) WriteHeader(code int) {
	if code >= 300 {
		g.failed = true
		g.status = code
		return
	}
	if code >= 200 {
		g.status = code
		for key, values := range g.header {
			if forwardSkipHeaders[key] {
				continue
			}
			g.dst.Header()[key] = append([]string(nil), values...)
		}
		if g.wroteHeader {
			return
		}
		g.wroteHeader = true
		g.dst.WriteHeader(code)
	}
}

func (g *streamGuard) Write(p []byte) (int, error) {
	if g.failed {
		return g.body.Write(p)
	}
	return g.dst.Write(p)
}

func (g *streamGuard) Flush() {
	if g.failed {
		return
	}
	if f, ok := g.dst.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *streamGuard) writeError(w http.ResponseWriter) {
	payload := g.body.Bytes()
	var object map[string]json.RawMessage
	if json.Unmarshal(payload, &object) != nil || object == nil {
		payload, _ = json.Marshal(map[string]any{
			"error": map[string]any{
				"code": "upstream_error", "type": "upstream_error",
				"message": "The inference provider rejected the request.",
			},
		})
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

var _ requestRewriter = (*rewriterState)(nil)
