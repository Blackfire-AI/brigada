package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// The retros group (§12.1, §14.5), read-only, behind `brigada retro`. A
// client or admin reads any project; a foreman token is walled into its
// own.

// handleRetroList reads one project's retro offers, newest first. The
// repo query parameter names the project; empty names a foreman's own,
// and for a client or admin the engine's only one.
func (s *Server) handleRetroList(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	repo := r.URL.Query().Get("repo")
	var project int64
	if id.role == roleForeman && repo == "" {
		project = id.project
	}
	list, err := s.eng.Retros(r.Context(), project, repo)
	switch {
	case errors.Is(err, engine.ErrNoProject):
		writeError(w, http.StatusNotFound, codeNotFound, err.Error())
		return
	case errors.Is(err, engine.ErrInvalidRepoURL):
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	case err != nil:
		s.writeInternal(w, r, "read the retros", err)
		return
	}
	if !id.mayTouchProject(list.ProjectID) {
		writeError(w, http.StatusForbidden, codeForbidden,
			"foreman token is scoped to project "+strconv.FormatInt(id.project, 10))
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// handleRetroGet reads one retro whole by its task id. A foreman asking
// for another project's retro hears not-found, so it learns nothing of
// ids not its own.
func (s *Server) handleRetroGet(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	task, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || task <= 0 {
		writeError(w, http.StatusBadRequest, codeBadRequest, "task id must be a positive integer")
		return
	}
	var project int64
	if id.role == roleForeman {
		project = id.project
	}
	detail, err := s.eng.Retro(r.Context(), project, task)
	if errors.Is(err, engine.ErrNoRetro) {
		writeError(w, http.StatusNotFound, codeNotFound, err.Error())
		return
	}
	if err != nil {
		s.writeInternal(w, r, "read the retro", err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// Retros reads one project's retro offers (§14.5). An empty repoURL
// names the engine's only project, or a foreman token's own.
func (c *Client) Retros(ctx context.Context, repoURL string) (engine.RetroList, error) {
	path := "/v1/retros"
	if repoURL != "" {
		path += "?repo=" + url.QueryEscape(repoURL)
	}
	var out engine.RetroList
	if err := c.call(ctx, http.MethodGet, path, nil, &out); err != nil {
		return engine.RetroList{}, err
	}
	return out, nil
}

// Retro reads one retro whole by its task id (§14.5).
func (c *Client) Retro(ctx context.Context, task int64) (engine.RetroDetail, error) {
	var out engine.RetroDetail
	if err := c.call(ctx, http.MethodGet, "/v1/retros/"+strconv.FormatInt(task, 10), nil, &out); err != nil {
		return engine.RetroDetail{}, err
	}
	return out, nil
}
