package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// releaseRequestBody is the body of POST /v1/releases (§7.1): the commit
// of the land target to release and the issues the release carries.
// RepoURL names the project for a client or admin token, whose token
// names none.
type releaseRequestBody struct {
	RepoURL string `json:"repo_url,omitempty"`
	SHA     string `json:"sha"`
	Issues  []int  `json:"issues,omitempty"`
}

// handleReleaseRequest is POST /v1/releases: the user's request. A
// refusal answers 400, and 409 when another release of the project is
// live; an unreadable tracker is a refusal too, never a 503, which a
// client retries.
func (s *Server) handleReleaseRequest(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	var req releaseRequestBody
	if !decodeJSON(w, r, &req) {
		return
	}
	project, ok := s.releaseProject(w, r, id, req.RepoURL)
	if !ok {
		return
	}
	res, err := s.eng.RequestRelease(r.Context(), engine.ReleaseRequest{Project: project, SHA: req.SHA, Issues: req.Issues})
	switch {
	case errors.Is(err, engine.ErrReleaseLive):
		writeError(w, http.StatusConflict, codeConflict, err.Error())
	case errors.Is(err, engine.ErrReleaseRefused):
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
	case errors.Is(err, engine.ErrNoProject):
		writeError(w, http.StatusNotFound, codeNotFound, err.Error())
	case err != nil:
		s.writeInternal(w, r, "request the release", err)
	default:
		writeJSON(w, http.StatusOK, res)
	}
}

// releaseProject resolves the project a release request is for: the one
// repo_url names. ok=false means the answer is written.
func (s *Server) releaseProject(w http.ResponseWriter, r *http.Request, id identity, repo string) (project int64, ok bool) {
	if repo == "" {
		writeError(w, http.StatusBadRequest, codeBadRequest, "repo_url is required: it names the project to release")
		return 0, false
	}
	err := s.st.View(r.Context(), func(tx *sql.Tx) error {
		var err error
		project, err = engine.LookupProjectTx(tx, repo)
		return err
	})
	switch {
	case errors.Is(err, engine.ErrInvalidRepoURL):
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return 0, false
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		s.writeInternal(w, r, "resolve the project", err)
		return 0, false
	case !id.mayTouchProject(project):
		writeError(w, http.StatusForbidden, codeForbidden, "a release request names its own project alone")
		return 0, false
	case err != nil:
		writeError(w, http.StatusNotFound, codeNotFound, "no project for repo "+engine.RedactRepoURL(repo))
		return 0, false
	}
	return project, true
}

// handleReleaseDecision is POST /v1/releases/{id}/approve and /reject: the
// user's decision on a held release. An unknown id answers 404, a release
// that is not held 409 naming its state.
func (s *Server) handleReleaseDecision(approve bool) handler {
	return func(w http.ResponseWriter, r *http.Request, _ identity) {
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		release, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, codeBadRequest, "release id must be an integer")
			return
		}
		decide := s.eng.RejectRelease
		if approve {
			decide = s.eng.ApproveRelease
		}
		res, err := decide(r.Context(), release)
		switch {
		case errors.Is(err, engine.ErrNoRelease):
			writeError(w, http.StatusNotFound, codeNotFound, err.Error())
		case errors.Is(err, engine.ErrReleaseNotHeld):
			writeError(w, http.StatusConflict, codeConflict, err.Error())
		case err != nil:
			s.writeInternal(w, r, "decide the release", err)
		default:
			writeJSON(w, http.StatusOK, res)
		}
	}
}

// RequestRelease asks for a release of the land target at sha (§7.1).
// repoURL names the project. idemKey, when set, makes a repeat of this
// one call answer the same release.
func (c *Client) RequestRelease(ctx context.Context, repoURL, sha string, issues []int, idemKey string) (engine.ReleaseRequested, error) {
	var out engine.ReleaseRequested
	body := releaseRequestBody{RepoURL: repoURL, SHA: sha, Issues: issues}
	if err := c.callKeyed(ctx, http.MethodPost, "/v1/releases", idemKey, body, &out); err != nil {
		return engine.ReleaseRequested{}, err
	}
	return out, nil
}

// ApproveRelease is the user's yes on a held release (§7.1).
func (c *Client) ApproveRelease(ctx context.Context, release int64) (engine.ReleaseDecided, error) {
	return c.decideRelease(ctx, release, "approve")
}

// RejectRelease is the user's no on a held release (§7.1).
func (c *Client) RejectRelease(ctx context.Context, release int64) (engine.ReleaseDecided, error) {
	return c.decideRelease(ctx, release, "reject")
}

func (c *Client) decideRelease(ctx context.Context, release int64, verb string) (engine.ReleaseDecided, error) {
	var out engine.ReleaseDecided
	path := "/v1/releases/" + strconv.FormatInt(release, 10) + "/" + verb
	if err := c.call(ctx, http.MethodPost, path, struct{}{}, &out); err != nil {
		return engine.ReleaseDecided{}, err
	}
	return out, nil
}
