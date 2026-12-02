// Package lambdart runs a net/http handler as an AWS Lambda function behind a Lambda Function
// URL, speaking the Lambda Runtime API directly so ptm needs no AWS SDK dependency.
//
// Function URL events use the API Gateway HTTP API payload format 2.0:
// https://docs.aws.amazon.com/lambda/latest/dg/urls-invocation.html
package lambdart

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const runtimeAPIVersion = "2018-06-01"

// Event is a Lambda Function URL request (payload format 2.0).
type Event struct {
	Version         string            `json:"version"`
	RawPath         string            `json:"rawPath"`
	RawQueryString  string            `json:"rawQueryString"`
	Cookies         []string          `json:"cookies,omitempty"`
	Headers         map[string]string `json:"headers"`
	Body            string            `json:"body,omitempty"`
	IsBase64Encoded bool              `json:"isBase64Encoded"`
	RequestContext  struct {
		DomainName string `json:"domainName"`
		RequestID  string `json:"requestId"`
		HTTP       struct {
			Method   string `json:"method"`
			Path     string `json:"path"`
			Protocol string `json:"protocol"`
			SourceIP string `json:"sourceIp"`
		} `json:"http"`
	} `json:"requestContext"`
}

// Response is a Lambda Function URL response.
type Response struct {
	StatusCode      int               `json:"statusCode"`
	Headers         map[string]string `json:"headers,omitempty"`
	Cookies         []string          `json:"cookies,omitempty"`
	Body            string            `json:"body"`
	IsBase64Encoded bool              `json:"isBase64Encoded"`
}

// ToRequest converts a Function URL event into an *http.Request bound to ctx.
func ToRequest(ctx context.Context, ev Event) (*http.Request, error) {
	method := ev.RequestContext.HTTP.Method
	if method == "" {
		return nil, fmt.Errorf("event has no requestContext.http.method (not a Function URL event?)")
	}
	path := ev.RawPath
	if path == "" {
		path = "/"
	}
	host := ev.RequestContext.DomainName
	if h := ev.Headers["host"]; h != "" {
		host = h
	}
	target := "https://" + host + path
	if ev.RawQueryString != "" {
		target += "?" + ev.RawQueryString
	}

	var body []byte
	if ev.IsBase64Encoded {
		b, err := base64.StdEncoding.DecodeString(ev.Body)
		if err != nil {
			return nil, fmt.Errorf("decode base64 body: %w", err)
		}
		body = b
	} else {
		body = []byte(ev.Body)
	}

	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range ev.Headers {
		req.Header.Set(k, v)
	}
	if len(ev.Cookies) > 0 {
		req.Header.Set("Cookie", strings.Join(ev.Cookies, "; "))
	}
	req.Host = host
	req.ContentLength = int64(len(body))
	req.RemoteAddr = ev.RequestContext.HTTP.SourceIP + ":0"
	req.RequestURI = path
	if ev.RawQueryString != "" {
		req.RequestURI += "?" + ev.RawQueryString
	}
	return req, nil
}

// Serve runs h for one event and returns the Function URL response.
func Serve(ctx context.Context, h http.Handler, ev Event) (Response, error) {
	req, err := ToRequest(ctx, ev)
	if err != nil {
		return Response{}, err
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return FromRecorder(rec), nil
}

// FromRecorder converts a recorded handler response. Set-Cookie headers go to Cookies, other
// multi-valued headers are comma-joined, and non-text bodies are base64-encoded.
func FromRecorder(rec *httptest.ResponseRecorder) Response {
	res := rec.Result()
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)

	out := Response{StatusCode: res.StatusCode, Headers: map[string]string{}}
	for k, vs := range res.Header {
		if strings.EqualFold(k, "Set-Cookie") {
			out.Cookies = append(out.Cookies, vs...)
			continue
		}
		out.Headers[k] = strings.Join(vs, ", ")
	}
	if isTextual(res.Header.Get("Content-Type"), body) {
		out.Body = string(body)
	} else {
		out.Body = base64.StdEncoding.EncodeToString(body)
		out.IsBase64Encoded = true
	}
	return out
}

func isTextual(contentType string, body []byte) bool {
	if len(body) == 0 {
		return true
	}
	if contentType != "" {
		mt, _, err := mime.ParseMediaType(contentType)
		if err == nil {
			switch {
			case strings.HasPrefix(mt, "text/"),
				mt == "application/json",
				strings.HasSuffix(mt, "+json"),
				mt == "application/xml",
				strings.HasSuffix(mt, "+xml"),
				mt == "application/javascript":
				return utf8.Valid(body)
			}
			return false
		}
	}
	return false
}

// Runtime is a client for the Lambda Runtime API.
type Runtime struct {
	base   string
	client *http.Client
	logger *log.Logger
}

// NewRuntime returns a client for the Runtime API at api (the AWS_LAMBDA_RUNTIME_API host:port).
func NewRuntime(api string, logger *log.Logger) *Runtime {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	// No client timeout: GET /next blocks until the next invocation arrives.
	return &Runtime{base: "http://" + api + "/" + runtimeAPIVersion, client: &http.Client{}, logger: logger}
}

type errorPayload struct {
	ErrorMessage string   `json:"errorMessage"`
	ErrorType    string   `json:"errorType"`
	StackTrace   []string `json:"stackTrace,omitempty"`
}

func (rt *Runtime) post(ctx context.Context, path string, v any, extra map[string]string) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.base+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := rt.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("runtime API %s: HTTP %d", path, resp.StatusCode)
	}
	return nil
}

// InitError reports a failure during initialization; Lambda then fails the invocation.
func (rt *Runtime) InitError(ctx context.Context, err error) error {
	return rt.post(ctx, "/runtime/init/error",
		errorPayload{ErrorMessage: err.Error(), ErrorType: "Runtime.InitError"},
		map[string]string{"Lambda-Runtime-Function-Error-Type": "Runtime.InitError"})
}

// Next waits for the next invocation and returns its request ID, deadline and raw event.
func (rt *Runtime) Next(ctx context.Context) (id string, deadline time.Time, event []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rt.base+"/runtime/invocation/next", nil)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	resp, err := rt.client.Do(req)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	defer resp.Body.Close()
	event, err = io.ReadAll(resp.Body)
	if err != nil {
		return "", time.Time{}, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, nil, fmt.Errorf("runtime API next: HTTP %d", resp.StatusCode)
	}
	id = resp.Header.Get("Lambda-Runtime-Aws-Request-Id")
	if id == "" {
		return "", time.Time{}, nil, fmt.Errorf("runtime API next: missing Lambda-Runtime-Aws-Request-Id")
	}
	if ms, perr := strconv.ParseInt(resp.Header.Get("Lambda-Runtime-Deadline-Ms"), 10, 64); perr == nil {
		deadline = time.UnixMilli(ms)
	}
	if trace := resp.Header.Get("Lambda-Runtime-Trace-Id"); trace != "" {
		_ = os.Setenv("_X_AMZN_TRACE_ID", trace)
	}
	return id, deadline, event, nil
}

// Run processes invocations with h until ctx is cancelled or the Runtime API fails.
func (rt *Runtime) Run(ctx context.Context, h http.Handler) error {
	for {
		id, deadline, raw, err := rt.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		resp, invokeErr := rt.invoke(ctx, h, deadline, raw)
		path := "/runtime/invocation/" + id
		if invokeErr != nil {
			rt.logger.Printf("invocation %s failed: %v", id, invokeErr)
			err = rt.post(ctx, path+"/error",
				errorPayload{ErrorMessage: invokeErr.Error(), ErrorType: "Runtime.HandlerError"},
				map[string]string{"Lambda-Runtime-Function-Error-Type": "Runtime.HandlerError"})
		} else {
			err = rt.post(ctx, path+"/response", resp, nil)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}

func (rt *Runtime) invoke(ctx context.Context, h http.Handler, deadline time.Time, raw []byte) (resp Response, err error) {
	defer func() {
		if p := recover(); p != nil {
			rt.logger.Printf("panic: %v\n%s", p, debug.Stack())
			err = fmt.Errorf("handler panic: %v", p)
		}
	}()
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	var ev Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		return Response{}, fmt.Errorf("decode event: %w", err)
	}
	return Serve(ctx, h, ev)
}
