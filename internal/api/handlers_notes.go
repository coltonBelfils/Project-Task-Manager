package api

import (
	"net/http"
	"strconv"

	"ptm/internal/httpcore"
	"ptm/internal/model"
	"ptm/internal/store"
)

// noteBody is a note as the web UI sends it. Fields left out of an edit stay as they are.
type noteBody struct {
	Title    *string   `json:"title"`
	Summary  *string   `json:"summary"`
	Body     *string   `json:"body"`
	Tags     *[]string `json:"tags"`
	FileRefs *[]string `json:"file_refs"`
	Pinned   *bool     `json:"pinned"`
	// The updated_at of the copy being edited; the write is refused if the note changed since.
	ExpectedUpdatedAt string `json:"expected_updated_at"`
}

func (b noteBody) input(projectKey string) store.NoteInput {
	return store.NoteInput{ProjectKey: projectKey, Title: b.Title, Summary: b.Summary, Body: b.Body,
		Tags: b.Tags, FileRefs: b.FileRefs, Pinned: b.Pinned, ExpectedUpdatedAt: b.ExpectedUpdatedAt}
}

func noteID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, model.NewAppError(model.ErrCodeValidation, "invalid note id "+strconv.Quote(r.PathValue("id")), "")
	}
	return id, nil
}

func (s *Server) handleListNotes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	archived := q.Get("archived") == "1" || q.Get("archived") == "true"
	notes, err := s.st(r).ListNotes(r.Context(), store.NoteFilter{ProjectKey: r.PathValue("key"), IncludeArchived: archived})
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, notes)
}

func (s *Server) handleAddNote(w http.ResponseWriter, r *http.Request) {
	var body noteBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	n, err := s.st(r).AddNote(r.Context(), body.input(r.PathValue("key")), role, name)
	s.writeNote(w, r, http.StatusCreated, "note_added", n, err)
}

func (s *Server) handleUpdateNote(w http.ResponseWriter, r *http.Request) {
	id, err := noteID(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	var body noteBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	key := r.PathValue("key")
	n, err := s.st(r).UpdateNote(r.Context(), key, id, body.input(key), role, name)
	s.writeNote(w, r, http.StatusOK, "note_updated", n, err)
}

// handleArchiveNote archives a note, or restores an archived one.
func (s *Server) handleArchiveNote(archive bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := noteID(r)
		if err != nil {
			writeAppError(w, err)
			return
		}
		var body noteBody
		if err := decodeJSON(w, r, &body); err != nil {
			writeAppError(w, err)
			return
		}
		role, name := actorFromRequest(r)
		write, action := s.st(r).ArchiveNoteAt, "note_archived"
		if !archive {
			write, action = s.st(r).RestoreNoteAt, "note_restored"
		}
		n, err := write(r.Context(), r.PathValue("key"), id, body.ExpectedUpdatedAt, role, name)
		s.writeNote(w, r, http.StatusOK, action, n, err)
	}
}

// writeNote answers a note write and tells the other open pages about it.
func (s *Server) writeNote(w http.ResponseWriter, r *http.Request, status int, action string, n model.Note, err error) {
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: action, Key: n.ProjectKey})
	httpcore.WriteData(w, status, n)
}
