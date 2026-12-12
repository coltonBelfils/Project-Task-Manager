package link

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var rateLimitedCategories = map[string]bool{
	"rate_limit":                true,
	"rate_limit_error":          true,
	"overloaded":                true,
	"overloaded_error":          true,
	"billing_error":             true,
	"account_on_hold":           true,
	"max_output_tokens":         true,
	"max_token_budget_exceeded": true,
	"quota_exceeded":            true,
	"resource_exhausted":        true,
	"insufficient_quota":        true,
}

var (
	identSlugPattern    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,40}$`)
	cleanCatPattern     = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)
	rateLimitProseMatch = regexp.MustCompile(`(?i)(rate[\s_-]*limit|too many requests|\b429\b|\b529\b|overloaded|quota|token (?:limit|budget|pool)|usage limit|hit your limit|out of (?:tokens|credits|usage)|credit balance|billing|resource[_\s-]*exhausted|capacity reached)`)
	overloadedMatch     = regexp.MustCompile(`(?i)(overloaded|\b529\b)`)
	billingMatch        = regexp.MustCompile(`(?i)(billing|credit balance|out of credits)`)
	quotaMatch          = regexp.MustCompile(`(?i)(quota|token (?:limit|budget|pool)|usage limit|hit your limit|out of (?:tokens|usage)|resource[_\s-]*exhausted)`)
)

// classifyFailure turns a provider failure hook payload into whether the agent is rate/token
// limited, a sanitized status note containing no raw error prose or secrets, and an optional
// best-effort UTC RFC3339 resume_at timestamp.
func classifyFailure(provider, ended, errField, errType, errMsg string, errDetails json.RawMessage, now time.Time) (rateLimited bool, statusNote, resumeAt string) {
	detailType, detailMsg := unpackErrorDetails(errDetails)

	cat := ""
	switch {
	case provider == "antigravity" && ended == "MAX_TOKEN_BUDGET_EXCEEDED":
		cat = "max_token_budget_exceeded"
	case strings.TrimSpace(errType) != "":
		cat = errType
	case detailType != "":
		cat = detailType
	case identSlugPattern.MatchString(strings.TrimSpace(errField)):
		cat = errField
	}

	var rawParts []string
	for _, s := range []string{errField, errMsg, detailMsg} {
		if t := strings.TrimSpace(s); t != "" {
			rawParts = append(rawParts, t)
		}
	}
	rawText := strings.Join(rawParts, " ")

	norm := sanitizeCategory(cat)
	switch {
	case rateLimitedCategories[norm]:
		rateLimited = true
	case rateLimitProseMatch.MatchString(rawText):
		rateLimited = true
		if norm == "" || norm == "unknown" || norm == "server_error" || norm == "error" {
			switch {
			case overloadedMatch.MatchString(rawText):
				norm = "overloaded"
			case billingMatch.MatchString(rawText):
				norm = "billing_error"
			case quotaMatch.MatchString(rawText):
				norm = "quota_exceeded"
			default:
				norm = "rate_limit"
			}
		}
	}

	if norm == "" || norm == "unknown" {
		if rateLimited {
			norm = "rate_limit"
		} else {
			norm = "provider_error"
		}
	}

	statusNote = norm
	if !rateLimited && norm != "provider_error" {
		statusNote = "provider error: " + norm
	}

	if ts, ok := parseResumeAt(rawText, now); ok {
		utc := ts.UTC()
		resumeAt = utc.Format(time.RFC3339)
		if utc.Format("2006-01-02") != now.UTC().Format("2006-01-02") {
			statusNote += fmt.Sprintf(" (resets at %s)", utc.Format("2006-01-02 15:04 UTC"))
		} else {
			statusNote += fmt.Sprintf(" (resets at %s)", utc.Format("15:04 UTC"))
		}
	}
	return rateLimited, statusNote, resumeAt
}

func sanitizeCategory(cat string) string {
	s := strings.ToLower(strings.TrimSpace(cat))
	s = strings.ReplaceAll(s, "-", "_")
	if !cleanCatPattern.MatchString(s) {
		return ""
	}
	return s
}

func unpackErrorDetails(raw json.RawMessage) (detailType, detailMsg string) {
	if len(raw) == 0 {
		return "", ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil {
		return "", asStr
	}
	var obj struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		msg := obj.Message
		if msg == "" {
			msg = obj.Error
		}
		return obj.Type, msg
	}
	return "", ""
}

const maxResumeHorizon = 14 * 24 * time.Hour

func validResumeWindow(t, now time.Time) bool {
	return t.After(now.Add(-time.Minute)) && !t.After(now.Add(maxResumeHorizon))
}

var (
	rfc3339Pattern = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[Tt ]\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:[Zz]|[+-]\d{2}:?\d{2})\b`)
	relCuePattern  = regexp.MustCompile(`(?i)(?:\b(?:resets?|try again|retry|available|refresh(?:es)?|wait)\b[^.\n;]{0,30}?\b(?:in|after)\b|\bretry[- ]after\b|\bwait\b)\s*[:\s]*((?:\d+\s*(?:days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b(?:\s*(?:and|,)?\s*)?)+)`)
	// compactDur splits "29h16m" into parts: a unit followed by a digit has no word boundary.
	compactDur     = regexp.MustCompile(`(\d\s?[dhms])(\d)`)
	durPartPattern = regexp.MustCompile(`(?i)(\d+)\s*(days?|d|hours?|hrs?|h|minutes?|mins?|m|seconds?|secs?|s)\b`)
	clockCueRe     = regexp.MustCompile(`(?i)\b(?:resets?|try again|retry|available|refresh(?:es)?)\b(?:\s*(?:on|at))?\s*(?:(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Sept|Oct|Nov|Dec)[a-z]*\.?\s+(\d{1,2})(?:st|nd|rd|th)?(?:,?\s*(\d{4}))?(?:,?\s*(?:at\s+)?)?)?(\d{1,2})(?::(\d{2}))?\s*(am|pm)?\b(?:\s*(?:\(([^)]+)\)|\b(UTC|GMT|Z|EST|EDT|CST|CDT|MST|MDT|PST|PDT|[A-Z][a-zA-Z0-9_+-]+/[A-Z][a-zA-Z0-9_+-]+)\b))?`)
)

func parseResumeAt(rawText string, now time.Time) (time.Time, bool) {
	if rawText == "" {
		return time.Time{}, false
	}

	// Strategy 1: explicit RFC3339 / ISO-8601 timestamp.
	for _, m := range rfc3339Pattern.FindAllString(rawText, -1) {
		if t, ok := parseISOTimestamp(m); ok && validResumeWindow(t, now) {
			return t, true
		}
	}

	// Strategy 2: relative duration after reset/retry cue.
	for _, m := range relCuePattern.FindAllStringSubmatch(compactDur.ReplaceAllString(rawText, "$1 $2"), -1) {
		if d, ok := parseDurationPhrase(m[1]); ok && d > 0 {
			cand := now.Add(d)
			if validResumeWindow(cand, now) {
				return cand, true
			}
		}
	}

	// Strategy 3: clock time (with optional date & timezone) after reset/retry cue.
	for _, m := range clockCueRe.FindAllStringSubmatch(rawText, -1) {
		monthStr, dayStr, yearStr := m[1], m[2], m[3]
		hourStr, minStr, ampm := m[4], m[5], strings.ToLower(m[6])
		tzStr := strings.TrimSpace(m[7])
		if tzStr == "" {
			tzStr = strings.TrimSpace(m[8])
		}
		// Require minutes (:MM) or am/pm so bare integers are not misread as clock times.
		if minStr == "" && ampm == "" {
			continue
		}
		hour, err := strconv.Atoi(hourStr)
		if err != nil {
			continue
		}
		minute := 0
		if minStr != "" {
			minute, err = strconv.Atoi(minStr)
			if err != nil || minute < 0 || minute > 59 {
				continue
			}
		}
		if ampm != "" {
			if hour < 1 || hour > 12 {
				continue
			}
			if ampm == "am" {
				if hour == 12 {
					hour = 0
				}
			} else if hour != 12 {
				hour += 12
			}
		} else if hour < 0 || hour > 23 {
			continue
		}

		loc := parseTimeLocation(tzStr, now.Location())
		if loc == nil {
			continue
		}
		ref := now.In(loc)
		var cand time.Time
		if monthStr != "" && dayStr != "" {
			mon, ok := parseMonth(monthStr)
			day, derr := strconv.Atoi(dayStr)
			if !ok || derr != nil || day < 1 || day > 31 {
				continue
			}
			year := ref.Year()
			hasYear := yearStr != ""
			if hasYear {
				y, yerr := strconv.Atoi(yearStr)
				if yerr != nil {
					continue
				}
				year = y
			}
			cand = time.Date(year, mon, day, hour, minute, 0, 0, loc)
			if !hasYear && cand.Before(now.Add(-24*time.Hour)) {
				cand = time.Date(year+1, mon, day, hour, minute, 0, 0, loc)
			}
		} else {
			cand = time.Date(ref.Year(), ref.Month(), ref.Day(), hour, minute, 0, 0, loc)
			if !cand.After(now) {
				cand = time.Date(ref.Year(), ref.Month(), ref.Day()+1, hour, minute, 0, 0, loc)
			}
		}
		if validResumeWindow(cand, now) {
			return cand, true
		}
	}

	return time.Time{}, false
}

func parseISOTimestamp(s string) (time.Time, bool) {
	norm := strings.ReplaceAll(strings.TrimSpace(s), " ", "T")
	if strings.HasSuffix(norm, "z") {
		norm = norm[:len(norm)-1] + "Z"
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05-0700",
		"2006-01-02T15:04-07:00",
		"2006-01-02T15:04Z",
		"2006-01-02T15:04-0700",
	} {
		if t, err := time.Parse(layout, norm); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func parseDurationPhrase(s string) (time.Duration, bool) {
	var total time.Duration
	matched := false
	for _, m := range durPartPattern.FindAllStringSubmatch(s, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil || n < 0 {
			continue
		}
		unit := strings.ToLower(m[2])
		switch {
		case strings.HasPrefix(unit, "d"):
			total += time.Duration(n) * 24 * time.Hour
		case strings.HasPrefix(unit, "h"):
			total += time.Duration(n) * time.Hour
		case strings.HasPrefix(unit, "m"):
			total += time.Duration(n) * time.Minute
		case strings.HasPrefix(unit, "s"):
			total += time.Duration(n) * time.Second
		}
		matched = true
	}
	return total, matched && total > 0
}

var tzAbbrOffsets = map[string]int{
	"UTC": 0,
	"GMT": 0,
	"Z":   0,
	"EST": -5 * 3600,
	"EDT": -4 * 3600,
	"CST": -6 * 3600,
	"CDT": -5 * 3600,
	"MST": -7 * 3600,
	"MDT": -6 * 3600,
	"PST": -8 * 3600,
	"PDT": -7 * 3600,
}

func parseTimeLocation(name string, def *time.Location) *time.Location {
	if name == "" {
		return def
	}
	if off, ok := tzAbbrOffsets[strings.ToUpper(name)]; ok {
		if off == 0 {
			return time.UTC
		}
		return time.FixedZone(strings.ToUpper(name), off)
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	return nil
}

func parseMonth(s string) (time.Month, bool) {
	switch strings.ToLower(s) {
	case "jan":
		return time.January, true
	case "feb":
		return time.February, true
	case "mar":
		return time.March, true
	case "apr":
		return time.April, true
	case "may":
		return time.May, true
	case "jun":
		return time.June, true
	case "jul":
		return time.July, true
	case "aug":
		return time.August, true
	case "sep", "sept":
		return time.September, true
	case "oct":
		return time.October, true
	case "nov":
		return time.November, true
	case "dec":
		return time.December, true
	}
	return 0, false
}
