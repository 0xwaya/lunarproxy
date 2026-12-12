package main

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPreviewOf(t *testing.T) {
	cases := []struct{ in, want string }{
		{"PONG", "PONG [4 chars]"},
		{"Tell me about dogs", "Tell me about dogs [18 chars]"},
		{"line one\nline two", "line one line two [17 chars]"},
		{"hello 世界", "hello 世界 [8 chars]"},
		{"   ", "[empty]"},
		{strings.Repeat("a", 100), strings.Repeat("a", 28) + " .... [100 chars]"},
	}
	for _, c := range cases {
		if got := previewOf(c.in); got != c.want {
			t.Errorf("previewOf(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestExtractPromptPreview(t *testing.T) {
	chat := []byte(`{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"Tell me about dogs"}]}`)
	if got := extractPromptPreview(chat); got != "Tell me about dogs" {
		t.Errorf("chat preview = %q", got)
	}
	twoUsers := []byte(`{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"a"},{"role":"user","content":"second"}]}`)
	if got := extractPromptPreview(twoUsers); got != "second" {
		t.Errorf("last user message should win, got %q", got)
	}
	parts := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"part one "},{"type":"image_url"},{"type":"text","text":"part two"}]}]}`)
	if got := extractPromptPreview(parts); got != "part one part two" {
		t.Errorf("content parts = %q", got)
	}
	if got := extractPromptPreview([]byte(`{"prompt":"Say hi"}`)); got != "Say hi" {
		t.Errorf("completion prompt = %q", got)
	}
	if got := extractPromptPreview([]byte("not json")); got != "" {
		t.Errorf("garbage should yield no preview, got %q", got)
	}
}

// lineCapture collects stage lines from handler goroutines.
type lineCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *lineCapture) say(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, line)
}

func (c *lineCapture) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func (c *lineCapture) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = nil
}

func TestRequestLifecycleStages(t *testing.T) {
	old := stillWaitingAfter
	stillWaitingAfter = 20 * time.Millisecond
	defer func() { stillWaitingAfter = old }()

	var sawBody bool
	var bodyMutex sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyMutex.Lock()
		sawBody = bytes.Contains(body, []byte("Tell me about dogs"))
		bodyMutex.Unlock()
		time.Sleep(150 * time.Millisecond) // long enough for ticks at 20ms
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}}

	caps := &lineCapture{}
	srv := httptest.NewServer(requestLifecycle(rp, false, caps.say))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"Tell me about dogs"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(respBody) != `{"ok":true}` {
		t.Fatalf("proxy passthrough broken: %d %s", resp.StatusCode, respBody)
	}
	bodyMutex.Lock()
	if !sawBody {
		t.Error("upstream did not receive the tee'd body")
	}
	bodyMutex.Unlock()

	lines := caps.snapshot()
	if len(lines) < 3 {
		t.Fatalf("expected stage lines, got %q", lines)
	}
	wantFirst := `Request received: "Tell me about dogs [18 chars]". Sending to remote model`
	if lines[0] != wantFirst {
		t.Errorf("first line = %q, want %q", lines[0], wantFirst)
	}
	if lines[len(lines)-1] != "Received response" {
		t.Errorf("last line = %q, want %q", lines[len(lines)-1], "Received response")
	}
	sawWaiting := false
	for _, l := range lines {
		if strings.HasPrefix(l, "Still waiting...") {
			sawWaiting = true
		}
	}
	if !sawWaiting {
		t.Errorf("no 'Still waiting...' tick during a slow request: %q", lines)
	}

	// A rewriter configured changes the destination wording.
	caps.reset()
	rwSrv := httptest.NewServer(requestLifecycle(rp, true, caps.say))
	defer rwSrv.Close()
	resp2, err := http.Post(rwSrv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"Tell me about dogs"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if got := caps.snapshot()[0]; got != `Request received: "Tell me about dogs [18 chars]". Sending to rewrite` {
		t.Errorf("rewriter destination line = %q", got)
	}

	// Non-POST requests are not reported.
	caps.reset()
	getResp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if lines := caps.snapshot(); len(lines) != 0 {
		t.Errorf("GET should not be reported, got %q", lines)
	}
}

func TestRewriterEndpoint(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://127.0.0.1:8012", "http://127.0.0.1:8012/v1/chat/completions"},
		{"http://127.0.0.1:8012/", "http://127.0.0.1:8012/v1/chat/completions"},
		{"http://127.0.0.1:8012/v1", "http://127.0.0.1:8012/v1/chat/completions"},
		{"http://127.0.0.1:8012/v1/chat/completions", "http://127.0.0.1:8012/v1/chat/completions"},
		{"http://127.0.0.1:8012/api/v1/", "http://127.0.0.1:8012/api/v1/chat/completions"},
	}
	for _, c := range cases {
		if got := rewriterEndpoint(c.in); got != c.want {
			t.Errorf("rewriterEndpoint(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestRewriterProxyLogsAndForwards(t *testing.T) {
	// The stub stands in for a local model server: it serves the /v1 endpoint
	// and answers with the rewriter's {"texts":[...]} contract.
	var gotPath, gotAuth string
	var gotBody []byte
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Server", "stub")
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"texts\":[\"Provide information about dogs.\"]}"}, "finish_reason":"stop"}]}`))
	}))
	defer real.Close()

	// Every configured-URL shape must land on the same real endpoint: the
	// daemon resolves the passthrough address (no path) to /v1/chat/completions
	// and posts there, and the passthrough forwards to the endpoint resolved
	// from the configured URL — never a doubled /v1/v1 path.
	for _, raw := range []string{real.URL, real.URL + "/v1", real.URL + "/v1/chat/completions"} {
		caps := &lineCapture{}
		rpw, err := newRewriterProxy(raw, caps.say)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, "http://"+rpw.Addr()+"/v1/chat/completions",
			strings.NewReader(`{"messages":[{"role":"user","content":"dogs"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(respBody), "Provide information about dogs.") {
			t.Fatalf("%s: response not forwarded verbatim: %d %s", raw, resp.StatusCode, respBody)
		}
		if resp.Header.Get("X-Server") != "stub" {
			t.Errorf("%s: ordinary response headers not forwarded", raw)
		}
		if gotPath != "/v1/chat/completions" {
			t.Errorf("%s: forwarded path = %q, want /v1/chat/completions (no doubled /v1)", raw, gotPath)
		}
		if gotAuth != "Bearer tok" {
			t.Errorf("%s: authorization not forwarded: %q", raw, gotAuth)
		}
		if !bytes.Contains(gotBody, []byte(`"content":"dogs"`)) {
			t.Errorf("%s: body not forwarded: %s", raw, gotBody)
		}
		want := `Rewrote: "Provide information about dogs. [31 chars]". Sending to remote model`
		if lines := caps.snapshot(); len(lines) != 1 || lines[0] != want {
			t.Errorf("%s: stage lines = %q, want [%q]", raw, caps.snapshot(), want)
		}
		rpw.Close()
	}

	// A failing rewriter is reported and its status passed through.
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer fail.Close()
	caps2 := &lineCapture{}
	rpw2, err := newRewriterProxy(fail.URL, caps2.say)
	if err != nil {
		t.Fatal(err)
	}
	defer rpw2.Close()
	resp2, err := http.Post("http://"+rpw2.Addr()+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != 500 {
		t.Errorf("error status not passed through: %d", resp2.StatusCode)
	}
	if lines := caps2.snapshot(); len(lines) != 1 || lines[0] != "Rewrite call failed: HTTP 500" {
		t.Errorf("failure lines = %q", caps2.snapshot())
	}
}

func TestRequestLifecyclePreservesStreaming(t *testing.T) {
	// The daemon streams SSE chunks one apart in time; the client must see
	// each chunk as it arrives. A wrapper that hides http.Flusher from the
	// reverse proxy's ResponseController would batch them until completion.
	old := stillWaitingAfter
	stillWaitingAfter = time.Hour // no ticks during this short test
	defer func() { stillWaitingAfter = old }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream has no flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		for _, chunk := range []string{"data: chunk0\n\n", "data: chunk1\n\n", "data: chunk2\n\n"} {
			_, _ = w.Write([]byte(chunk))
			flusher.Flush()
			time.Sleep(60 * time.Millisecond)
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}, FlushInterval: -1}
	srv := httptest.NewServer(requestLifecycle(rp, false, func(string) {}))
	defer srv.Close()

	// POST, not GET: the lifecycle wrapper (and its flushing) only guards
	// POST bodies — a GET would bypass the very path under test.
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("content type = %q, want text/event-stream", ct)
	}
	br := bufio.NewReader(resp.Body)
	var arrivals []time.Duration
	start := time.Now()
	for len(arrivals) < 4 {
		line, rerr := br.ReadString('\n')
		if rerr != nil {
			break
		}
		if strings.HasPrefix(line, "data:") {
			arrivals = append(arrivals, time.Since(start))
		}
	}
	if len(arrivals) != 4 {
		t.Fatalf("got %d data lines, want 4", len(arrivals))
	}
	// The stream takes ~180ms; buffered delivery would collapse all four
	// chunks into a few milliseconds at the end.
	if span := arrivals[3] - arrivals[0]; span < 100*time.Millisecond {
		t.Errorf("SSE arrived buffered: all chunks within %v (stream spans ~180ms)", span)
	}
}

func TestRequestLifecycleSSEKeepAlive(t *testing.T) {
	// A silent stretch inside an SSE stream must not reach the client as
	// silence: the watchdog injects comment lines (invisible to SSE parsers)
	// between the real chunks.
	oldA, oldC := sseKeepAliveAfter, sseKeepAliveCheck
	sseKeepAliveAfter, sseKeepAliveCheck = 80*time.Millisecond, 10*time.Millisecond
	defer func() { sseKeepAliveAfter, sseKeepAliveCheck = oldA, oldC }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream has no flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("data: chunk0\n\n"))
		flusher.Flush()
		time.Sleep(400 * time.Millisecond) // several keep-alive windows of silence
		_, _ = w.Write([]byte("data: chunk1\n\n"))
		flusher.Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}, FlushInterval: -1}
	srv := httptest.NewServer(requestLifecycle(rp, false, func(string) {}))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	i0 := strings.Index(text, "chunk0")
	ik := strings.Index(text, ": keep-alive")
	i1 := strings.Index(text, "chunk1")
	if i0 < 0 || i1 < 0 {
		t.Fatalf("chunks missing from %q", text)
	}
	if ik < 0 {
		t.Fatalf("no keep-alive comment during the silent gap: %q", text)
	}
	if !(i0 < ik && ik < i1) {
		t.Errorf("keep-alive should sit between the chunks: %q", text)
	}
}

func TestRequestLifecycleNoKeepAliveForJSON(t *testing.T) {
	// Injection is for event streams only: a JSON body must arrive exactly
	// as the daemon sent it, however long the silence before it.
	oldA, oldC := sseKeepAliveAfter, sseKeepAliveCheck
	sseKeepAliveAfter, sseKeepAliveCheck = 30*time.Millisecond, 10*time.Millisecond
	defer func() { sseKeepAliveAfter, sseKeepAliveCheck = oldA, oldC }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}, FlushInterval: -1}
	srv := httptest.NewServer(requestLifecycle(rp, false, func(string) {}))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != `{"ok":true}` {
		t.Errorf("non-SSE response altered: %q", body)
	}
}

func TestServeRewriterPassthrough(t *testing.T) {
	// Unconfigured: any stale rewriter setting (e.g. a dead passthrough
	// address from a previous run) must be cleared from the daemon profile.
	args, has, err := serveRewriterPassthrough(&Config{}, []string{"--relay-url="})
	if err != nil || has {
		t.Fatalf("unconfigured: err=%v has=%v", err, has)
	}
	if len(args) != 2 || args[0] != "--relay-url=" || args[1] != "--clear-rewriter" {
		t.Fatalf("unconfigured args = %q", args)
	}
	// Configured: the daemon is handed the passthrough address plus model.
	args, has, err = serveRewriterPassthrough(&Config{RewriterURL: "http://127.0.0.1:1", RewriterModel: "m"}, []string{"--relay-url="})
	if err != nil || !has {
		t.Fatalf("configured: err=%v has=%v", err, has)
	}
	if len(args) != 5 || args[1] != "--rewriter-url" || !strings.HasPrefix(args[2], "http://127.0.0.1:") ||
		args[3] != "--rewriter-model" || args[4] != "m" {
		t.Fatalf("configured args = %q", args)
	}
}
