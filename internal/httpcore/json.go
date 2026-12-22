// Package httpcore is the plumbing ptm's two HTTP servers share: the web UI's (internal/api)
// and the hosted one (internal/remote). It holds what must not drift between them: who a
// request runs as, which sites may send one, which proxy headers count, and how bodies and
// errors look (PTM-870).
package httpcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"ptm/internal/model"
)

// WriteJSON writes v as the response body. Nothing ptm answers may be cached: it is one user's
// data, and it changes.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil { // a bug: v holds something JSON cannot say
		status, b = http.StatusInternalServerError, []byte(`{"ok":false,"error":{"code":"INTERNAL_ERROR","message":"the reply could not be encoded"}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

// WriteData writes the success envelope {"ok": true, "data": ...}.
func WriteData(w http.ResponseWriter, status int, data any) {
	WriteJSON(w, status, map[string]any{"ok": true, "data": data})
}

// WriteError writes the error envelope {"ok": false, "error": {code, message, hint}} with the
// HTTP status for err's code. An error that is not an AppError is ptm's own problem and may name
// files or SQL: logf (which may be nil) gets it, and the client only learns that it happened.
func WriteError(w http.ResponseWriter, err error, logf func(string, ...any)) {
	var appErr *model.AppError
	if !errors.As(err, &appErr) {
		if logf != nil {
			logf("internal error: %v", err)
		}
		appErr = model.NewAppError(model.ErrCodeGeneral, "internal error", "The server's log says what went wrong.")
	}
	WriteErrorStatus(w, model.HTTPStatusFor(appErr), appErr)
}

// WriteErrorStatus is WriteError with an HTTP status that err's code does not give.
func WriteErrorStatus(w http.ResponseWriter, status int, err *model.AppError) {
	WriteJSON(w, status, map[string]any{"ok": false, "error": err})
}

// MaxBodyBytes is DecodeJSON's limit for ordinary requests.
const MaxBodyBytes = 2 << 20

// DecodeJSON reads the JSON object in the request body into v. An empty body leaves v alone.
// With strict it also refuses fields v does not have.
func DecodeJSON(w http.ResponseWriter, r *http.Request, v any, limit int64, strict bool) error {
	invalid := func(why any) error {
		return model.NewAppError(model.ErrCodeValidation, fmt.Sprintf("invalid JSON body: %v", why), "")
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return invalid(err)
	}
	if dec.More() {
		return invalid("trailing data")
	}
	return nil
}
