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
	Title    *string             `json:"title"`
	Summary  *string             `json:"summary"`
	Body     *string             `json:"body"`
	Audience *model.NoteAudience `json:"audience"`
	Tags     *[]string           `json:"tags"`
	FileRefs *[]string           `json:"file_refs"`
	Pinned   *bool               `json:"pinned"`
	// The updated_at of the copy being edited; the write is refused if the note changed since.
	ExpectedUpdatedAt string `json:"expected_updated_at"`
}

func (b noteBody) input(projectKey string) store.NoteInput {
	return store.NoteInput{ProjectKey: projectKey, Audience: b.Audience, Title: b.Title, Summary: b.Summary, Body: b.Body,
		Tags: b.Tags, FileRefs: b.FileRefs, Pinned: b.Pinned, ExpectedUpdatedAt: b.ExpectedUpdatedAt}
}

func noteID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, model.NewAppError(model.ErrCodeValidation, "invalid note id "+strconv.Quote(r.PathValue("id")), "")
	}
	return id, nil
}

func (s *Server) requireGlobalNote(r *http.Request, id int64) bool {
	n, err := s.st(r).GetNote(r.Context(), "", id)
	if err != nil {
		return false
	}
	return n.Global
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

// handleArchiveNote archives a project note, or restores an archived one.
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

func (s *Server) handleListGlobalNotes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	archived := q.Get("archived") == "1" || q.Get("archived") == "true"
	notes, err := s.st(r).ListNotes(r.Context(), store.NoteFilter{
		GlobalOnly:      true,
		ProjectKey:      q.Get("project"),
		IncludeArchived: archived,
	})
	if err != nil {
		writeAppError(w, err)
		return
	}
	httpcore.WriteData(w, http.StatusOK, notes)
}

func (s *Server) handleAddGlobalNote(w http.ResponseWriter, r *http.Request) {
	var body noteBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	in := body.input("")
	in.Global = true
	n, err := s.st(r).AddNote(r.Context(), in, role, name)
	s.writeNoteEvent(w, r, http.StatusCreated, "note_added", "", n, err)
}

func (s *Server) handleUpdateGlobalNote(w http.ResponseWriter, r *http.Request) {
	id, err := noteID(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	if !s.requireGlobalNote(r, id) {
		writeAppError(w, model.NewAppError(model.ErrCodeNotFound, "global note "+strconv.FormatInt(id, 10)+" not found", ""))
		return
	}
	var body noteBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	n, err := s.st(r).UpdateNote(r.Context(), "", id, body.input(""), role, name)
	s.writeNoteEvent(w, r, http.StatusOK, "note_updated", "", n, err)
}

func (s *Server) handleArchiveGlobalNote(archive bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := noteID(r)
		if err != nil {
			writeAppError(w, err)
			return
		}
		if !s.requireGlobalNote(r, id) {
			writeAppError(w, model.NewAppError(model.ErrCodeNotFound, "global note "+strconv.FormatInt(id, 10)+" not found", ""))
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
		n, err := write(r.Context(), "", id, body.ExpectedUpdatedAt, role, name)
		s.writeNoteEvent(w, r, http.StatusOK, action, "", n, err)
	}
}

func (s *Server) handleResetBuiltinNote(w http.ResponseWriter, r *http.Request) {
	id, err := noteID(r)
	if err != nil {
		writeAppError(w, err)
		return
	}
	role, name := actorFromRequest(r)
	n, err := s.st(r).ResetBuiltinNote(r.Context(), id, false, role, name)
	s.writeNoteEvent(w, r, http.StatusOK, "note_updated", "", n, err)
}

func (s *Server) handleMuteGlobalNote(muted bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := noteID(r)
		if err != nil {
			writeAppError(w, err)
			return
		}
		key := r.PathValue("key")
		role, name := actorFromRequest(r)
		action := "note_muted"
		if !muted {
			action = "note_unmuted"
		}
		n, err := s.st(r).SetProjectNoteMute(r.Context(), key, id, muted, false, role, name)
		s.writeNoteEvent(w, r, http.StatusOK, action, key, n, err)
	}
}

// writeNote answers a project note write and tells the other open pages about it.
func (s *Server) writeNote(w http.ResponseWriter, r *http.Request, status int, action string, n model.Note, err error) {
	s.writeNoteEvent(w, r, status, action, n.ProjectKey, n, err)
}

func (s *Server) writeNoteEvent(w http.ResponseWriter, r *http.Request, status int, action, eventKey string, n model.Note, err error) {
	if err != nil {
		writeAppError(w, err)
		return
	}
	s.publish(r, ChangeEvent{Source: "api", Action: action, Key: eventKey})
	httpcore.WriteData(w, status, n)
}
