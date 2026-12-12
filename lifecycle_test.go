package main

import (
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

func TestRewriterProxyLogsAndForwards(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody []byte
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Provide information about dogs."}}]}`))
	}))
	defer real.Close()

	caps := &lineCapture{}
	// Pass a full endpoint URL: the suffix must be stripped so the daemon's
	// own /chat/completions append lands on the same place.
	rpw, err := newRewriterProxy(real.URL+"/chat/completions", caps.say)
	if err != nil {
		t.Fatal(err)
	}
	defer rpw.Close()

	req, _ := http.NewRequest(http.MethodPost, "http://"+rpw.Addr()+"/chat/completions",
		strings.NewReader(`{"messages":[{"role":"user","content":"dogs"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(respBody), "Provide information about dogs.") {
		t.Fatalf("response not forwarded verbatim: %d %s", resp.StatusCode, respBody)
	}
	if gotPath != "/chat/completions" {
		t.Errorf("forwarded path = %q", gotPath)
	}
	if gotAuth != "Bearer tok" {
		t.Errorf("authorization not forwarded: %q", gotAuth)
	}
	if !bytes.Contains(gotBody, []byte(`"content":"dogs"`)) {
		t.Errorf("body not forwarded: %s", gotBody)
	}
	want := `Rewrote: "Provide information about dogs. [31 chars]". Sending to remote model`
	if lines := caps.snapshot(); len(lines) != 1 || lines[0] != want {
		t.Errorf("stage lines = %q, want [%q]", caps.snapshot(), want)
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
	resp2, err := http.Post("http://"+rpw2.Addr()+"/chat/completions", "application/json", strings.NewReader(`{}`))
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
