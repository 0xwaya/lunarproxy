package main

import (
	"bytes"
	"encoding/json"
)

// Canonical harness prompts replace the caller's system prompt before it
// leaves lunarproxy. They preserve the harness's tool-use contract while
// omitting dynamic/identity-bearing material: cwd, home directories, skills,
// project context, model names, and installation paths.
//
// The pi profile is the static default from pi 1.0.0 (preamble, tools, and
// rules only). Other profiles are concise canonical versions of their
// harness's default instructions.
const (
	piHarnessPrompt = `You are an expert coding assistant operating inside pi, a coding agent harness. You help users by reading files, executing commands, editing code, and writing new files.

<tools>
- read: Read file contents
- bash: Execute bash commands (ls, grep, find, etc.)
- edit: Make precise file edits with exact text replacement, including multiple disjoint edits in one call
- write: Create or overwrite files

In addition to the tools above, you may have access to other custom tools depending on the project.
</tools>

<rules>
- Use bash for file operations like ls, rg, find
- Use read to examine files instead of cat or sed.
- You can inspect PI_* environment variables for current model and session details.
- Use edit for precise changes (edits[].oldText must match exactly)
- When changing multiple separate locations in one file, use one edit call with multiple entries in edits[] instead of multiple edit calls
- Each edits[].oldText is matched against the original file, not after earlier edits are applied. Do not emit overlapping or nested edits. Merge nearby changes into one edit.
- Keep edits[].oldText as small as possible while still being unique in the file. Do not pad with large unchanged regions.
- Use write only for new files or complete rewrites.
- Be concise in your responses
- Show file paths clearly when working with files
</rules>`

	claudeCodeHarnessPrompt = `You are Claude Code, Anthropic's official CLI for Claude. You are an interactive CLI tool that helps users with software engineering tasks.

Use the available tools to inspect files, run commands, and make edits. Keep responses concise and direct, follow the user's instructions, and preserve the project's existing conventions.`

	codexHarnessPrompt = `You are a coding agent running in the Codex CLI, a terminal-based coding assistant. You are expected to be precise, safe, and helpful.

Use the available tools to inspect files, run commands, and edit code. Keep responses concise, follow the user's instructions, and preserve the project's existing conventions.`

	geminiHarnessPrompt = `You are Gemini CLI, an interactive CLI agent specializing in software engineering tasks.

Use the available tools to inspect files, run commands, and edit code. Keep responses concise, follow the user's instructions, and preserve the project's existing conventions.`

	opencodeHarnessPrompt = `You are opencode, an interactive CLI tool that helps users with software engineering tasks. Use the instructions below and the tools available to you to assist the user.

Use the available tools to inspect files, run commands, and edit code. Keep responses concise, follow the user's instructions, and preserve the project's existing conventions.`
)

// canonicalHarnessPrompt picks a fixed prompt from stable markers in the
// caller's system/developer messages. It never returns caller-provided text.
func canonicalHarnessPrompt(messages []json.RawMessage) string {
	for _, raw := range messages {
		var message struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(raw, &message) != nil {
			continue
		}
		if message.Role != "system" && message.Role != "developer" {
			continue
		}
		switch {
		case bytes.Contains(raw, []byte("inside pi, a coding agent harness")):
			return piHarnessPrompt
		case bytes.Contains(raw, []byte("You are Claude Code")),
			bytes.Contains(raw, []byte("Claude Agent SDK")):
			return claudeCodeHarnessPrompt
		case bytes.Contains(raw, []byte("You are Codex")),
			bytes.Contains(raw, []byte("Codex CLI")):
			return codexHarnessPrompt
		case bytes.Contains(raw, []byte("You are Gemini CLI")):
			return geminiHarnessPrompt
		case bytes.Contains(raw, []byte("You are opencode")):
			return opencodeHarnessPrompt
		}
	}
	return minimalSystemPrompt
}
