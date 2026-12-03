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
)

// MaxHTTPBodyBytes caps the size of one MCP HTTP request body.
const MaxHTTPBodyBytes = 4 << 20

// HTTPHandler serves the MCP Streamable HTTP transport in its stateless, JSON-only form:
// each POST carries one JSON-RPC message (or a batch) and gets a single application/json
// reply. ptm never sends server-initiated messages, so there is no SSE stream (GET returns
// 405, as the spec allows) and no session to DELETE. Authentication and Origin checks are
// the caller's job: wrap this handler (see internal/remote).
func (s *Server) HTTPHandler() http.Handler {
	return http.HandlerFunc(s.serveHTTP)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeHTTPError(w, http.StatusMethodNotAllowed, codeInvalidRequest,
			"this MCP server is stateless and JSON-only: send JSON-RPC messages with POST")
		return
	}

	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			writeHTTPError(w, http.StatusUnsupportedMediaType, codeInvalidRequest,
				fmt.Sprintf("unsupported Content-Type %q: use application/json", ct))
			return
		}
	}

	if v := strings.TrimSpace(r.Header.Get("MCP-Protocol-Version")); v != "" && !slices.Contains(supportedProtocolVersions, v) {
		writeHTTPError(w, http.StatusBadRequest, codeInvalidRequest,
			fmt.Sprintf("unsupported MCP-Protocol-Version %q (supported: %s)", v, strings.Join(supportedProtocolVersions, ", ")))
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxHTTPBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeHTTPError(w, http.StatusRequestEntityTooLarge, codeInvalidRequest,
				fmt.Sprintf("request body exceeds %d bytes", MaxHTTPBodyBytes))
			return
		}
		writeHTTPError(w, http.StatusBadRequest, codeParseError, fmt.Sprintf("read request body: %v", err))
		return
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		writeHTTPError(w, http.StatusBadRequest, codeInvalidRequest, "empty request body")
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
			writeHTTPError(w, http.StatusBadRequest, codeParseError, fmt.Sprintf("parse error: %v", err))
			return
		}
		if len(msgs) == 0 {
			writeHTTPError(w, http.StatusBadRequest, codeInvalidRequest, "empty JSON-RPC batch")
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
		writeJSON(w, http.StatusOK, resps)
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
	}
	writeJSON(w, status, resp)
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

func writeJSON(w http.ResponseWriter, status int, v any) {
	payload, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

func writeHTTPError(w http.ResponseWriter, status, code int, msg string) {
	writeJSON(w, status, errorResponse(json.RawMessage("null"), code, msg, nil))
}
