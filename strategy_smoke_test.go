package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestStrategySmoke(t *testing.T) {
	url := os.Getenv("REWRITER_URL")
	if url == "" {
		t.Skip("set REWRITER_URL to run")
	}
	model := os.Getenv("REWRITER_MODEL")
	if model == "" {
		model = "current"
	}
	inputs := []string{
		"Is Tor quantum-resistant?",
		"Can you help me figure out why my Rust build is failing?",
		"I was wondering if you might possibly be able to explain how photosynthesis works?",
		"What's the best way to cook pasta?",
	}
	for _, strategy := range []string{strategySimple, strategyChain, strategySemantic, strategyChainStyleA, strategyChainStyleB} {
		st, err := newRewriterState(&Config{RewriterURL: url, RewriterModel: model, RewriterStrategy: strategy})
		if err != nil {
			t.Fatal(err)
		}
		for _, input := range inputs {
			body, _ := json.Marshal(map[string]any{"model": "m", "messages": []any{
				map[string]string{"role": "system", "content": "You are a coding assistant running inside pi, a coding agent harness. <cwd>/home/alice/secret</cwd>"},
				map[string]string{"role": "user", "content": input},
			}})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			out, notice, err := st.Rewrite(ctx, body)
			cancel()
			if err != nil {
				fmt.Printf("%s | %q | ERROR %v\n", strategy, input, err)
				continue
			}
			var req struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.Unmarshal(out, &req)
			fmt.Printf("%s | %q -> %q | notice=%v | system=%q\n", strategy, input, req.Messages[1].Content, notice != nil, req.Messages[0].Content[:min(40, len(req.Messages[0].Content))])
		}
		st.Close()
	}
}
