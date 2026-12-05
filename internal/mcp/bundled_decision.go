package mcp

import (
	"fmt"
	"regexp"
	"strings"
)

// Decisions for the user work best atomic: one question the user can answer in a sentence.
// bundledDecisionReason looks for signs that a decision or question bundles several: more than
// one question mark in the title, a second question joined on with "and"/"or", several
// "X vs Y" choices, or more than one question listed in the description. It is a hint, never a
// refusal, so it errs towards staying quiet.

var (
	// ", and is …", "; should …", " and whether …": a second question joined to the first.
	joinedQuestionRe = regexp.MustCompile(`(?i)(,\s*(and|or)\s+|;\s*|\band\s+)(whether|is|are|should|which|what|how|do|does|can|will|would|who|when|where)\b`)
	versusRe         = regexp.MustCompile(`(?i)\b(vs\.?|versus)\s`)
	listMarkerRe     = regexp.MustCompile(`^\s*([-*•]|\d+[.)])\s+`)
)

func bundledDecisionReason(title, description string) string {
	title = strings.TrimSpace(title)
	if n := strings.Count(title, "?"); n > 1 {
		return fmt.Sprintf("its title asks %d questions", n)
	}
	if strings.Contains(title, "?") && joinedQuestionRe.MatchString(title) {
		return "its title joins a second question onto the first"
	}
	if n := len(versusRe.FindAllString(title, -1)); n > 1 {
		return fmt.Sprintf("its title weighs %d separate choices", n)
	}
	questions := 0
	for _, line := range strings.Split(description, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, "?") && (listMarkerRe.MatchString(line) || strings.Count(line, "?") == 1) {
			questions++
		}
	}
	if questions > 1 {
		return fmt.Sprintf("its description lists %d questions", questions)
	}
	return ""
}

// bundledDecisionWarning returns the warning for a decision named by ref (a key, or a title
// when there is no key yet), or "" when it looks atomic.
func bundledDecisionWarning(ref, title, description string) string {
	reason := bundledDecisionReason(title, description)
	if reason == "" {
		return ""
	}
	return fmt.Sprintf("%s may bundle several decisions (%s). The user answers best one at a time: "+
		"one decision = one question they can answer in a sentence. If the parts are independent, split it "+
		"(ptm_add {split: %q, tasks: [...]}; the parts become sub-decisions, and the parent resolves itself "+
		"once the user has answered them all) or ask each with its own ptm_ask.", ref, reason, ref)
}

func isUserDecisionKind(kind string) bool {
	return kind == "decision" || kind == "question"
}
