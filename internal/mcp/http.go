package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"

	"ptm/internal/httpcore"
)

// MaxHTTPBodyBytes caps the size of one MCP HTTP request body.
const MaxHTTPBodyBytes = 4 << 20

// HTTPHandler serves the MCP Streamable HTTP transport in its stateless, JSON-only form:
// each POST carries one JSON-RPC message (or a batch) and gets a single application/json
// reply. ptm never sends server-initiated messages, so there is no SSE stream (GET returns
// 405, as the spec allows) and no session to DELETE. Authentication and Origin checks are
// the caller's job: wrap this handler (internal/httpcore).
func (s *Server) HTTPHandler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var body []byte
	refuse := func(status, code int, msg string) {
		s.logRefusal(r, body, status, msg)
		httpcore.WriteJSON(w, status, errorResponse(json.RawMessage("null"), code, msg, nil))
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		refuse(http.StatusMethodNotAllowed, codeInvalidRequest,
			"this MCP server is stateless and JSON-only: send JSON-RPC messages with POST")
		return
	}

	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			refuse(http.StatusUnsupportedMediaType, codeInvalidRequest,
				fmt.Sprintf("unsupported Content-Type %q: use application/json", ct))
			return
		}
	}

	// Read before the version is checked, so that a refusal can be logged with its method.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxHTTPBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			refuse(http.StatusRequestEntityTooLarge, codeInvalidRequest,
				fmt.Sprintf("request body exceeds %d bytes", MaxHTTPBodyBytes))
			return
		}
		refuse(http.StatusBadRequest, codeParseError, fmt.Sprintf("read request body: %v", err))
		return
	}

	// A client that also speaks a newer revision tries that first. This answer is no error of
	// that revision, which tells the client to go on with initialize (2026-07-28, versioning).
	if v := protocolVersion(r); v != "" && !slices.Contains(supportedProtocolVersions, v) {
		refuse(http.StatusBadRequest, codeInvalidRequest,
			fmt.Sprintf("unsupported MCP-Protocol-Version %q (supported: %s)", v, strings.Join(supportedProtocolVersions, ", ")))
		return
	}

	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		refuse(http.StatusBadRequest, codeInvalidRequest, "empty request body")
		return
	}

	ctx := r.Context()
	// The stateless transport has no initialize handshake per request; the User-Agent is the
	// best name for the client that feedback can get.
	if ua := strings.TrimSpace(r.UserAgent()); ua != "" {
		s.sess.setClientIfUnknown(ua)
	}

	if body[0] == '[' {
		var msgs []json.RawMessage
		if err := json.Unmarshal(body, &msgs); err != nil {
			refuse(http.StatusBadRequest, codeParseError, fmt.Sprintf("parse error: %v", err))
			return
		}
		if len(msgs) == 0 {
			refuse(http.StatusBadRequest, codeInvalidRequest, "empty JSON-RPC batch")
			return
		}
		var resps []*jsonRPCResponse
		for _, m := range msgs {
			if resp := s.processHTTPMessage(ctx, m); resp != nil {
				resps = append(resps, resp)
			}
		}
		if len(resps) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		httpcore.WriteJSON(w, http.StatusOK, resps)
		return
	}

	resp := s.processHTTPMessage(ctx, body)
	if resp == nil {
		// Notifications and client responses get 202 Accepted with no body.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	status := http.StatusOK
	if resp.Error != nil && (resp.Error.Code == codeParseError || resp.Error.Code == codeInvalidRequest) {
		status = http.StatusBadRequest
		s.logRefusal(r, body, status, resp.Error.Message)
	}
	httpcore.WriteJSON(w, status, resp)
}

func protocolVersion(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("MCP-Protocol-Version"))
}

// logRefusal notes why a request was refused. Of the request it names only the protocol version
// and the method: the rest is the user's.
func (s *Server) logRefusal(r *http.Request, body []byte, status int, reason string) {
	if s.opts.Logf == nil {
		return
	}
	var msg struct {
		Method string `json:"method"`
	}
	_ = json.Unmarshal(body, &msg)
	s.opts.Logf("mcp refused %d version=%.32q method=%.64q: %.200q", status, protocolVersion(r), msg.Method, reason)
}

// processHTTPMessage handles one JSON-RPC message. It returns nil for notifications and for
// JSON-RPC responses sent by the client (ptm never issues requests, so those are ignored).
func (s *Server) processHTTPMessage(ctx context.Context, msg json.RawMessage) *jsonRPCResponse {
	var probe struct {
		Method *string         `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(msg, &probe); err == nil && probe.Method == nil && (probe.Result != nil || probe.Error != nil) {
		return nil
	}
	return s.processLine(ctx, msg)
}
