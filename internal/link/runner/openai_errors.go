package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// APIError is a classified failure of one OpenAI-compatible request. Message is redacted.
type APIError struct {
	Status int
	// Category is a short slug: rate_limit, quota_exceeded, concurrency_limit,
	// request_too_large, billing_error, overloaded, server_error, auth_error,
	// model_not_found, bad_request, network_error, bad_response, ...
	Category string
	Code     string // provider error code, e.g. Z.ai "1302"
	Message  string
	// RateLimited means the provider refused for limits or quota, not for the request
	// itself: the orchestrator should retry later or fail over to another provider.
	RateLimited bool
	// Transient errors are retried in the run (with backoff) before giving up.
	Transient  bool
	RetryAfter time.Duration // 0 when the provider did not say
	ResumeAt   time.Time     // zero when unknown
}

func (e *APIError) Error() string {
	s := e.Category
	if e.Status > 0 {
		s += fmt.Sprintf(" (HTTP %d", e.Status)
		if e.Code != "" {
			s += ", code " + e.Code
		}
		s += ")"
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// retryWait says whether to retry in the run and how long to wait first. A rate limit is
// waited out only when the provider names a wait no longer than maxWait; a concurrency
// limit or a transient error backs off.
func (e *APIError) retryWait(backoff, maxWait time.Duration) (time.Duration, bool) {
	switch {
	case e.Category == "concurrency_limit":
		if e.RetryAfter > 0 {
			return e.RetryAfter, e.RetryAfter <= maxWait
		}
		return backoff, true
	case e.RateLimited:
		if e.Category == "rate_limit" && e.RetryAfter > 0 && e.RetryAfter <= maxWait {
			return e.RetryAfter, true
		}
		return 0, false
	case e.Transient:
		if e.RetryAfter > 0 {
			return e.RetryAfter, e.RetryAfter <= maxWait
		}
		return backoff, true
	}
	return 0, false
}

// errorStatus turns a request failure into the run's final status.
func errorStatus(err error, now time.Time) RunStatus {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return RunStatus{State: StateFailed, Error: err.Error()}
		}
		return RunStatus{State: StateFailed, Error: TailExcerpt(err.Error(), 400)}
	}
	st := RunStatus{State: StateFailed, Error: TailExcerpt(apiErr.Error(), 400)}
	if apiErr.RateLimited {
		st.State = StateRateLimited
		resume := apiErr.ResumeAt
		if resume.IsZero() && apiErr.RetryAfter > 0 {
			resume = now.Add(apiErr.RetryAfter)
		}
		if !resume.IsZero() {
			st.ResumeAt = resume.UTC().Format(time.RFC3339)
		}
	}
	return st
}

var rateLimitText = regexp.MustCompile(`(?i)(rate[\s_-]*limit|too many requests|\b429\b|\b529\b|overloaded|quota|token (?:limit|budget|pool)|usage limit|hit your limit|out of (?:tokens|credits|usage)|credit balance|billing|resource[_\s-]*exhausted|capacity reached)`)

// SaysRateLimited reports whether an error's text says that the account, not the request, is the
// problem: a rate limit, a spent quota or credit, or an overloaded provider. It is for harnesses
// that report prose; an API's status and codes say more (classifyAPIError).
func SaysRateLimited(text string) bool { return rateLimitText.MatchString(text) }

var (
	quotaText       = regexp.MustCompile(`(?i)(quota|per day|daily|per month|monthly|tokens per day|\bTPD\b|\bRPD\b|free[- ]tier limit|spending cap|exhausted|neurons)`)
	tooLargeText    = regexp.MustCompile(`(?i)(request too large|tokens per minute|\bTPM\b|context[_ ]length|too many tokens|maximum context)`)
	overloadedText  = regexp.MustCompile(`(?i)(overloaded|capacity|unavailable)`)
	zaiConcurrency  = map[string]bool{"1302": true, "1305": true}
	zaiQuota        = map[string]bool{"1113": true, "1308": true, "1310": true}
	errMessageLimit = 300
)

// classifyAPIError reads an error response: its status, its rate-limit headers and its
// body ({"error": {...}}, a bare {"error": "..."}, or Cloudflare's {"errors": [...]}).
func classifyAPIError(status int, h http.Header, raw []byte, now time.Time, scrub func(string) string) *APIError {
	code, typ, msg := parseErrorBody(raw)
	if status/100 == 2 {
		// An error in a 200 body: OpenRouter puts the upstream status in error.code.
		if n, err := strconv.Atoi(code); err == nil && n >= 400 && n < 600 {
			status = n
		} else {
			status = 0
		}
	}
	e := &APIError{Status: status, Code: code, Message: scrub(TailExcerpt(msg, errMessageLimit))}
	e.RetryAfter, e.ResumeAt = retryAfter(h, now)
	text := strings.Join([]string{typ, code, msg}, " ")
	lowerTyp := strings.ToLower(typ + " " + code)

	switch {
	case zaiConcurrency[code]:
		e.Category, e.RateLimited, e.Transient = "concurrency_limit", true, true
	case zaiQuota[code]:
		e.Category, e.RateLimited = "quota_exceeded", true
	case status == http.StatusTooManyRequests:
		e.RateLimited = true
		switch {
		case strings.Contains(lowerTyp, "insufficient_quota") || strings.Contains(lowerTyp, "resource_exhausted") || quotaText.MatchString(text):
			e.Category = "quota_exceeded"
		default:
			e.Category = "rate_limit"
		}
	case status == http.StatusRequestEntityTooLarge:
		// Groq answers 413 when one request exceeds the model's tokens-per-minute cap: no
		// wait helps; route the prompt to a provider with more headroom.
		e.Category, e.RateLimited = "request_too_large", true
	case status == http.StatusPaymentRequired:
		e.Category, e.RateLimited = "billing_error", true
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.Category = "auth_error"
		if quotaText.MatchString(text) {
			e.Category, e.RateLimited = "quota_exceeded", true
		}
	case status == http.StatusNotFound || status == http.StatusGone:
		e.Category = "model_not_found"
	case status == http.StatusRequestTimeout:
		e.Category, e.Transient = "timeout", true
	case status == http.StatusServiceUnavailable || status == 529:
		e.Category, e.Transient = "overloaded", true
	case status >= 500:
		e.Category, e.Transient = "server_error", true
		if overloadedText.MatchString(text) {
			e.Category = "overloaded"
		}
	case status == http.StatusBadRequest && tooLargeText.MatchString(text):
		e.Category = "request_too_large"
		if strings.Contains(strings.ToLower(text), "per minute") || strings.Contains(text, "TPM") {
			e.RateLimited = true
		}
	case status >= 400:
		e.Category = "bad_request"
	default:
		e.Category, e.Transient = "provider_error", true
	}
	return e
}

func parseErrorBody(raw []byte) (code, typ, msg string) {
	var env struct {
		Error  json.RawMessage `json:"error"`
		Errors []struct {
			Code    json.RawMessage `json:"code"`
			Message string          `json:"message"`
		} `json:"errors"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return "", "", strings.TrimSpace(string(raw))
	}
	if len(env.Error) > 0 {
		var s string
		if json.Unmarshal(env.Error, &s) == nil {
			return "", "", s
		}
		var obj struct {
			Code    json.RawMessage `json:"code"`
			Type    string          `json:"type"`
			Status  string          `json:"status"`
			Message string          `json:"message"`
		}
		if json.Unmarshal(env.Error, &obj) == nil {
			return rawCode(obj.Code), firstNonBlank(obj.Type, obj.Status), obj.Message
		}
	}
	if len(env.Errors) > 0 {
		return rawCode(env.Errors[0].Code), "", env.Errors[0].Message
	}
	return "", "", firstNonBlank(env.Message, strings.TrimSpace(string(raw)))
}

func rawCode(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str
	}
	return s
}

// retryAfter reads Retry-After (seconds or HTTP date), OpenAI/Groq x-ratelimit-reset-*
// ("1m30.5s", "20ms") and OpenRouter's X-RateLimit-Reset (Unix milliseconds).
func retryAfter(h http.Header, now time.Time) (time.Duration, time.Time) {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil && n >= 0 {
			d := time.Duration(n * float64(time.Second))
			return d, now.Add(d)
		}
		if t, err := http.ParseTime(v); err == nil {
			d := t.Sub(now)
			if d < 0 {
				d = 0
			}
			return d, t
		}
	}
	var longest time.Duration
	for _, k := range []string{"X-Ratelimit-Reset-Requests", "X-Ratelimit-Reset-Tokens"} {
		if d, err := time.ParseDuration(strings.TrimSpace(h.Get(k))); err == nil && d > longest {
			longest = d
		}
	}
	if longest > 0 {
		return longest, now.Add(longest)
	}
	if v := strings.TrimSpace(h.Get("X-Ratelimit-Reset")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			var t time.Time
			switch {
			case n > 1e12:
				t = time.UnixMilli(n)
			case n > 1e9:
				t = time.Unix(n, 0)
			default:
				d := time.Duration(n) * time.Second
				return d, now.Add(d)
			}
			if d := t.Sub(now); d > 0 {
				return d, t
			}
		}
	}
	return 0, time.Time{}
}
