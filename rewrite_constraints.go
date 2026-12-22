package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Small rewriter models sometimes drop explicit numbers or answer-length
// directives while still returning fluent text. The helpers below detect
// those losses and restore a neutral copy of the missing constraint onto
// the rewritten prompt so the target model still sees it. Falling back to
// the original prompt would leak writing style, so restoration keeps the
// rewrite and only puts back the dropped requirement.

type lengthConstraint struct {
	count  int
	unit   string
	bound  string
	phrase string
}

type droppedConstraints struct {
	lengths []lengthConstraint
	numbers []string
	words   []string
}

func (d droppedConstraints) empty() bool {
	return len(d.lengths) == 0 && len(d.numbers) == 0 && len(d.words) == 0
}

func (d droppedConstraints) summary() string {
	parts := make([]string, 0, len(d.lengths)+len(d.numbers)+len(d.words))
	for _, c := range d.lengths {
		parts = append(parts, c.phrase)
	}
	parts = append(parts, d.numbers...)
	parts = append(parts, d.words...)
	return strings.Join(parts, ", ")
}

var (
	lengthConstraintRE = regexp.MustCompile(`(?i)\b(?:(under|within|at most|maximum(?: of)?|max|no more than|less than|fewer than)\s+)?(one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|thirteen|fourteen|fifteen|sixteen|seventeen|eighteen|nineteen|twenty|\d+|a single|single)\s*[- ]\s*(sentences?|lines?|paragraphs?|words?|bullets?(?:\s+points?)?)\b`)
	inAUnitRE          = regexp.MustCompile(`(?i)\bin\s+(?:a|one|1|single)\s+(sentence|line|paragraph|word)\b`)
	digitTokenRE       = regexp.MustCompile(`\d+(?:[.,]\d+)*`)
	writtenQuantityRE  = regexp.MustCompile(`(?i)\b(one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|thirteen|fourteen|fifteen|sixteen|seventeen|eighteen|nineteen|twenty)\s+([A-Za-z]{3,})\b`)
)

var numberWords = map[string]int{
	"zero": 0, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5,
	"six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10,
	"eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15,
	"sixteen": 16, "seventeen": 17, "eighteen": 18, "nineteen": 19, "twenty": 20,
}

var digitWords = func() map[int]string {
	out := make(map[int]string, len(numberWords))
	for word, n := range numberWords {
		out[n] = word
	}
	return out
}()

var quantityStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"that": true, "this": true, "these": true, "those": true, "about": true,
	"into": true, "onto": true, "over": true, "under": true, "after": true,
	"before": true, "than": true, "then": true, "them": true, "they": true,
	"of": true, "or": true, "another": true, "more": true, "such": true,
}

var lengthUnits = map[string]bool{
	"sentence": true, "sentences": true, "line": true, "lines": true,
	"paragraph": true, "paragraphs": true, "word": true, "words": true,
	"bullet": true, "bullets": true,
}

func parseCount(raw string) (int, bool) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "a single" || raw == "single" {
		return 1, true
	}
	if n, ok := numberWords[raw]; ok {
		return n, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func canonicalUnit(raw string) string {
	raw = strings.ToLower(strings.Join(strings.Fields(raw), " "))
	switch {
	case strings.HasPrefix(raw, "sentence"):
		return "sentence"
	case strings.HasPrefix(raw, "line"):
		return "line"
	case strings.HasPrefix(raw, "paragraph"):
		return "paragraph"
	case strings.HasPrefix(raw, "word"):
		return "word"
	case strings.HasPrefix(raw, "bullet"):
		return "bullet"
	default:
		return raw
	}
}

func extractLengthConstraints(text string) []lengthConstraint {
	seen := map[string]bool{}
	var out []lengthConstraint
	add := func(c lengthConstraint) {
		key := fmt.Sprintf("%s:%d:%s", c.bound, c.count, c.unit)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, c)
	}
	for _, match := range lengthConstraintRE.FindAllStringSubmatch(text, -1) {
		count, ok := parseCount(match[2])
		if !ok {
			continue
		}
		add(lengthConstraint{
			count:  count,
			unit:   canonicalUnit(match[3]),
			bound:  strings.ToLower(strings.TrimSpace(match[1])),
			phrase: strings.Join(strings.Fields(match[0]), " "),
		})
	}
	for _, match := range inAUnitRE.FindAllStringSubmatch(text, -1) {
		add(lengthConstraint{
			count:  1,
			unit:   canonicalUnit(match[1]),
			phrase: strings.Join(strings.Fields(match[0]), " "),
		})
	}
	return out
}

func countForms(n int) []string {
	forms := []string{strconv.Itoa(n)}
	if word, ok := digitWords[n]; ok {
		forms = append(forms, word)
	}
	if n == 1 {
		forms = append(forms, "a", "single", "a single")
	}
	return forms
}

func unitForms(unit string) []string {
	switch unit {
	case "sentence":
		return []string{"sentence", "sentences"}
	case "line":
		return []string{"line", "lines", "one-liner", "one-liners", "oneliner", "oneliners"}
	case "paragraph":
		return []string{"paragraph", "paragraphs"}
	case "word":
		return []string{"word", "words"}
	case "bullet":
		return []string{"bullet", "bullets", "bullet point", "bullet points"}
	default:
		return []string{unit}
	}
}

func rewriteKeepsBound(rewritten, bound string) bool {
	if bound == "" {
		return true
	}
	lower := strings.ToLower(rewritten)
	for _, synonym := range []string{
		"under", "below", "within", "at most", "maximum", "max",
		"no more than", "less than", "fewer than", "up to",
	} {
		if containsPhrase(lower, synonym) {
			return true
		}
	}
	return false
}

func rewriteKeepsLength(rewritten string, c lengthConstraint) bool {
	if !rewriteKeepsBound(rewritten, c.bound) {
		return false
	}
	lower := strings.ToLower(rewritten)
	if c.unit == "line" && c.count == 1 && (containsPhrase(lower, "one-liner") || containsPhrase(lower, "one liner") || containsPhrase(lower, "oneliner")) {
		return true
	}
	for _, count := range countForms(c.count) {
		for _, unit := range unitForms(c.unit) {
			if containsPhrase(lower, count+" "+unit) || containsPhrase(lower, count+"-"+unit) {
				return true
			}
			if c.count == 1 && (containsPhrase(lower, "in a "+unit) || containsPhrase(lower, "in one "+unit) || containsPhrase(lower, "in 1 "+unit)) {
				return true
			}
		}
	}
	return false
}

func containsPhrase(text, phrase string) bool {
	text = strings.ToLower(text)
	phrase = strings.ToLower(phrase)
	if phrase == "" {
		return false
	}
	for i := 0; i < len(text); {
		j := strings.Index(text[i:], phrase)
		if j < 0 {
			return false
		}
		start := i + j
		end := start + len(phrase)
		leftOK := start == 0 || !isWordChar(rune(text[start-1]))
		rightOK := end == len(text) || !isWordChar(rune(text[end]))
		if leftOK && rightOK {
			return true
		}
		i = start + 1
	}
	return false
}

func normalizeDigitToken(token string) string {
	token = strings.ReplaceAll(token, ",", "")
	if strings.Count(token, ".") == 1 {
		return token
	}
	return strings.ReplaceAll(token, ".", "")
}

func extractDigitTokens(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, token := range digitTokenRE.FindAllString(text, -1) {
		norm := normalizeDigitToken(token)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	return out
}

func rewriteKeepsDigit(rewritten, token string) bool {
	for _, got := range extractDigitTokens(rewritten) {
		if got == token {
			return true
		}
	}
	if n, err := strconv.Atoi(token); err == nil {
		if word, ok := digitWords[n]; ok && hasWord(rewritten, word) {
			return true
		}
	}
	return false
}

func extractWrittenQuantities(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, match := range writtenQuantityRE.FindAllStringSubmatch(text, -1) {
		word := strings.ToLower(match[1])
		noun := strings.ToLower(match[2])
		if quantityStopwords[noun] || lengthUnits[noun] || strings.HasPrefix(noun, "bullet") {
			continue
		}
		if seen[word] {
			continue
		}
		seen[word] = true
		out = append(out, word)
	}
	return out
}

func rewriteKeepsWrittenNumber(rewritten, word string) bool {
	if hasWord(rewritten, word) {
		return true
	}
	if n, ok := numberWords[word]; ok {
		return rewriteKeepsDigit(rewritten, strconv.Itoa(n))
	}
	return false
}

func hasWord(text, word string) bool {
	return containsPhrase(text, word)
}

func isWordChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func findDroppedConstraints(original, rewritten string) droppedConstraints {
	var dropped droppedConstraints
	for _, c := range extractLengthConstraints(original) {
		if !rewriteKeepsLength(rewritten, c) {
			dropped.lengths = append(dropped.lengths, c)
		}
	}
	for _, token := range extractDigitTokens(original) {
		if !rewriteKeepsDigit(rewritten, token) {
			dropped.numbers = append(dropped.numbers, token)
		}
	}
	for _, word := range extractWrittenQuantities(original) {
		if !rewriteKeepsWrittenNumber(rewritten, word) {
			dropped.words = append(dropped.words, word)
		}
	}
	return dropped
}

func restoreDroppedConstraints(rewritten string, dropped droppedConstraints) string {
	if dropped.empty() {
		return rewritten
	}
	parts := make([]string, 0, len(dropped.lengths)+len(dropped.numbers)+len(dropped.words))
	seen := map[string]bool{}
	add := func(part string) {
		part = strings.TrimSpace(part)
		if part == "" || seen[strings.ToLower(part)] {
			return
		}
		seen[strings.ToLower(part)] = true
		parts = append(parts, part)
	}
	for _, c := range dropped.lengths {
		add(c.phrase)
	}
	for _, token := range dropped.numbers {
		add(token)
	}
	for _, word := range dropped.words {
		add(word)
	}
	restored := strings.TrimSpace(rewritten)
	if restored != "" && !strings.HasSuffix(restored, ".") && !strings.HasSuffix(restored, "?") && !strings.HasSuffix(restored, "!") {
		restored += "."
	}
	return restored + " Keep these constraints: " + strings.Join(parts, "; ") + "."
}

func preserveRewriteConstraints(original, rewritten string) (string, droppedConstraints) {
	dropped := findDroppedConstraints(original, rewritten)
	if dropped.empty() {
		return rewritten, dropped
	}
	return restoreDroppedConstraints(rewritten, dropped), dropped
}

func (rp *rewriterProxy) enforceRewriteConstraints(originals, rewritten []string) []string {
	if len(originals) != len(rewritten) {
		return rewritten
	}
	out := make([]string, len(rewritten))
	var summaries []string
	for i := range rewritten {
		fixed, dropped := preserveRewriteConstraints(originals[i], rewritten[i])
		out[i] = fixed
		if !dropped.empty() {
			summaries = append(summaries, dropped.summary())
		}
	}
	if len(summaries) > 0 && rp != nil && rp.say != nil {
		rp.say("Rewrite dropped constraints (" + strings.Join(summaries, "; ") + "); restored them on the rewritten prompt.")
	}
	return out
}

func rewriterResponseTexts(body []byte) ([]string, bool) {
	content := chatChoiceContent(body)
	if content == "" {
		return nil, false
	}
	var output struct {
		Texts []string `json:"texts"`
	}
	if json.Unmarshal([]byte(content), &output) != nil || len(output.Texts) == 0 {
		return nil, false
	}
	return output.Texts, true
}

func replaceRewriterResponseTexts(body []byte, texts []string) []byte {
	content, _ := json.Marshal(map[string]any{"texts": texts})
	var result map[string]any
	if json.Unmarshal(body, &result) != nil {
		return buildRewriterResponse(texts)
	}
	choices, _ := result["choices"].([]any)
	if len(choices) != 1 {
		return buildRewriterResponse(texts)
	}
	choice, _ := choices[0].(map[string]any)
	if choice == nil {
		return buildRewriterResponse(texts)
	}
	message, _ := choice["message"].(map[string]any)
	if message == nil {
		return buildRewriterResponse(texts)
	}
	message["content"] = string(content)
	raw, err := json.Marshal(result)
	if err != nil {
		return buildRewriterResponse(texts)
	}
	return raw
}

func (rp *rewriterProxy) repairRewriterResponse(requestBody, responseBody []byte) []byte {
	_, originals, err := extractRequestTexts(requestBody)
	if err != nil {
		return responseBody
	}
	rewritten, ok := rewriterResponseTexts(responseBody)
	if !ok || len(rewritten) != len(originals) {
		return responseBody
	}
	fixed := rp.enforceRewriteConstraints(originals, rewritten)
	changed := false
	for i := range fixed {
		if fixed[i] != rewritten[i] {
			changed = true
			break
		}
	}
	if !changed {
		return responseBody
	}
	return replaceRewriterResponseTexts(responseBody, fixed)
}
