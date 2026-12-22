package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPreserveRewriteConstraintsIssueExamples(t *testing.T) {
	cases := []struct {
		name      string
		original  string
		rewritten string
		wantDrop  bool
		wantKeep  []string
	}{
		{
			name:      "simple drops one sentence",
			original:  "whats the deal w/ cats, one sentence pls",
			rewritten: "what is the situation with cats",
			wantDrop:  true,
			wantKeep:  []string{"one sentence"},
		},
		{
			name:      "simple drops one line",
			original:  "yo whats a lunarpunk, one line",
			rewritten: "define lunarpunk briefly",
			wantDrop:  true,
			wantKeep:  []string{"one line"},
		},
		{
			name:      "chain weakens one line to a nutshell",
			original:  "yo whats a lunarpunk, one line",
			rewritten: "What is lunar punk in a nutshell?",
			wantDrop:  true,
			wantKeep:  []string{"one line"},
		},
		{
			name:      "rewrite already kept one sentence",
			original:  "whats the deal w/ cats, one sentence pls",
			rewritten: "About cats, say it in one sentence.",
			wantDrop:  false,
		},
		{
			name:      "a sentence preserves one sentence",
			original:  "whats the deal w/ cats, one sentence pls",
			rewritten: "Explain cats in a sentence.",
			wantDrop:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, dropped := preserveRewriteConstraints(tc.original, tc.rewritten)
			if dropped.empty() == tc.wantDrop {
				t.Fatalf("dropped=%q empty=%v, wantDrop=%v", dropped.summary(), dropped.empty(), tc.wantDrop)
			}
			if !tc.wantDrop {
				if got != tc.rewritten {
					t.Fatalf("preserved rewrite changed: %q", got)
				}
				return
			}
			if !strings.Contains(got, tc.rewritten) {
				t.Fatalf("restored text lost the rewrite: %q", got)
			}
			for _, keep := range tc.wantKeep {
				if !strings.Contains(strings.ToLower(got), keep) {
					t.Fatalf("restored text %q missing %q", got, keep)
				}
			}
			if again, droppedAgain := preserveRewriteConstraints(tc.original, got); !droppedAgain.empty() || again != got {
				t.Fatalf("second pass still dropped %q: %q", droppedAgain.summary(), again)
			}
		})
	}
}

func TestDroppedNumbersAreRestored(t *testing.T) {
	got, dropped := preserveRewriteConstraints("List 5 causes of the 2008 crash.", "List the causes of the crash.")
	if dropped.empty() {
		t.Fatal("expected dropped numbers")
	}
	if !strings.Contains(got, "5") || !strings.Contains(got, "2008") {
		t.Fatalf("numbers not restored: %q", got)
	}

	kept, dropped := preserveRewriteConstraints("List 5 causes.", "List five causes.")
	if !dropped.empty() || kept != "List five causes." {
		t.Fatalf("word form should preserve digit: dropped=%q text=%q", dropped.summary(), kept)
	}

	kept, dropped = preserveRewriteConstraints("Give five examples.", "Give 5 examples.")
	if !dropped.empty() || kept != "Give 5 examples." {
		t.Fatalf("digit form should preserve written number: dropped=%q text=%q", dropped.summary(), kept)
	}
}

func TestDroppedLengthAndFormatConstraints(t *testing.T) {
	cases := []struct {
		original  string
		rewritten string
		want      string
	}{
		{"Summarize the paper in 50 words.", "Summarize the paper.", "50 words"},
		{"Return 3 bullet points.", "Return the main points.", "3 bullet points"},
		{"Answer in two paragraphs.", "Answer the question.", "two paragraphs"},
		{"Keep the answer under 100 words.", "Keep the answer short.", "under 100 words"},
		{"Give a one-sentence definition of entropy.", "Define entropy.", "one-sentence"},
	}
	for _, tc := range cases {
		got, dropped := preserveRewriteConstraints(tc.original, tc.rewritten)
		if dropped.empty() {
			t.Errorf("%q -> %q: expected a dropped constraint", tc.original, tc.rewritten)
			continue
		}
		if !strings.Contains(strings.ToLower(got), strings.ToLower(tc.want)) {
			t.Errorf("restored %q missing %q", got, tc.want)
		}
	}

	kept, dropped := preserveRewriteConstraints("Return 3 bullet points.", "Return three bullet points.")
	if !dropped.empty() || kept != "Return three bullet points." {
		t.Fatalf("equivalent bullet constraint rewritten: dropped=%q text=%q", dropped.summary(), kept)
	}
}

func TestNormalPromptsHaveNoConstraintFalsePositives(t *testing.T) {
	cases := [][2]string{
		{"Tell me about dogs", "Provide information about dogs."},
		{"What's the best way to cook pasta?", "What is the best method for cooking pasta?"},
		{"Can you help me figure out why my Rust build is failing?", "Diagnose the failing Rust build."},
		{"I was wondering if you might possibly be able to explain how photosynthesis works?", "Explain how photosynthesis works."},
		{"Is Tor quantum-resistant?", "Is Tor resistant to quantum attacks?"},
		{"one of the reasons caches fail", "A common cause of cache failure."},
		{"Explain this sentence from the paper.", "Explain the quoted sentence from the paper."},
		{"Read the first line of the file.", "Read the first line of the file."},
	}
	for _, tc := range cases {
		got, dropped := preserveRewriteConstraints(tc[0], tc[1])
		if !dropped.empty() {
			t.Errorf("%q -> %q falsely dropped %q", tc[0], tc[1], dropped.summary())
		}
		if got != tc[1] {
			t.Errorf("%q -> %q was rewritten to %q", tc[0], tc[1], got)
		}
	}
}

func TestSimpleForwarderRestoresDroppedConstraints(t *testing.T) {
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"texts\":[\"what is the situation with cats\"]}"}}]}`))
	}))
	defer real.Close()

	caps := &lineCapture{}
	rpw, err := newRewriterProxy(real.URL, caps.say)
	if err != nil {
		t.Fatal(err)
	}
	defer rpw.Close()

	input, _ := json.Marshal(map[string]any{"texts": []string{"whats the deal w/ cats, one sentence pls"}})
	reqBody, _ := json.Marshal(map[string]any{
		"model": "m",
		"messages": []map[string]string{
			{"role": "user", "content": string(input)},
		},
	})
	resp, err := http.Post("http://"+rpw.Addr()+"/v1/chat/completions", "application/json", strings.NewReader(string(reqBody)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	texts, ok := rewriterResponseTexts(raw)
	if !ok || len(texts) != 1 {
		t.Fatalf("response texts = %q ok=%v body=%s", texts, ok, raw)
	}
	if !strings.Contains(texts[0], "what is the situation with cats") || !strings.Contains(texts[0], "one sentence") {
		t.Fatalf("forwarder did not restore the dropped constraint: %q", texts[0])
	}
	found := false
	for _, line := range caps.snapshot() {
		if strings.Contains(line, "Rewrite dropped constraints") && strings.Contains(line, "one sentence") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing constraint warning: %q", caps.snapshot())
	}
}

func TestRewriteTextsRestoresDroppedConstraints(t *testing.T) {
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"texts\":[\"define lunarpunk briefly\"]}"}}]}`))
	}))
	defer real.Close()

	rpw, err := newRewriterProxy(real.URL, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer rpw.Close()

	out, err := rpw.rewriteTexts(t.Context(), []string{"yo whats a lunarpunk, one line"}, strategySimple, "m", "", "Rewrite.")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || !strings.Contains(out[0], "define lunarpunk briefly") || !strings.Contains(out[0], "one line") {
		t.Fatalf("rewriteTexts = %q", out)
	}
}
