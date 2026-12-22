package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Blackfire-AI/brigada/internal/engine"
)

// handleProjectSettings serves a project's editable settings (§6.3): PUT
// applies key=value pairs, GET reads every key's effective value. Both
// are the user's (client, admin); the foreman does not edit the limit
// that governs its own plans.
func (s *Server) handleProjectSettings(w http.ResponseWriter, r *http.Request, id identity) {
	if r.Method != http.MethodPut && r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, codeMethodNotAllowed,
			"method "+r.Method+" is not allowed here; want PUT or GET")
		return
	}
	if id.role != roleClient && id.role != roleAdmin {
		writeError(w, http.StatusForbidden, codeForbidden,
			fmt.Sprintf("role %q may not call this endpoint", id.role))
		return
	}
	if r.Method == http.MethodPut {
		s.idempotent(s.handleSettingsSet)(w, r, id)
		return
	}
	repo := r.URL.Query().Get("repo")
	if repo == "" {
		writeError(w, http.StatusBadRequest, codeBadRequest, "the repo query parameter is required")
		return
	}
	got, err := s.eng.ProjectSettings(r.Context(), repo)
	if errors.Is(err, engine.ErrInvalidRepoURL) {
		writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
		return
	}
	if err != nil {
		s.writeInternal(w, r, "read the project settings", err)
		return
	}
	if got == nil {
		writeError(w, http.StatusNotFound, codeNotFound, "no project for repo "+engine.RedactRepoURL(repo))
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// handleSettingsSet applies the settings; the engine's refusals (unknown
// key, bad value) are the caller's own and answer 400.
func (s *Server) handleSettingsSet(w http.ResponseWriter, r *http.Request, _ identity) {
	var req settingsSetRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	got, err := s.eng.SetProjectSettings(engine.WithDefaultBranch(r.Context(), req.DefaultBranch), req.RepoURL, req.Values)
	if err != nil {
		if errors.Is(err, engine.ErrInvalidSetting) {
			writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
			return
		}
		s.writeInternal(w, r, "set the project settings", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// settingsSetRequest is the PUT body's shape: which repo, and the
// key → value pairs to apply (an empty value resets the key).
type settingsSetRequest struct {
	RepoURL string            `json:"repo_url"`
	Values  map[string]string `json:"values"`
	// DefaultBranch is the branch a project this call creates records; the
	// engine ignores it for a project that exists. Empty means main.
	DefaultBranch string `json:"default_branch,omitempty"`
}

// SetProjectSettings applies key=value pairs to the repo's project.
func (c *Client) SetProjectSettings(ctx context.Context, repoURL string, values map[string]string) (engine.ProjectSettings, error) {
	var out engine.ProjectSettings
	if err := c.call(ctx, http.MethodPut, "/v1/projects/settings", settingsSetRequest{RepoURL: repoURL, Values: values, DefaultBranch: c.defaultBranch}, &out); err != nil {
		return engine.ProjectSettings{}, err
	}
	return out, nil
}

// handleProjectImport imports a project.yaml the client read (§13.1): the
// body carries the file's content, never a path. One import is one step:
// the settings, the skills_dir, the role files' texts and the skills land
// in one store transaction, and a file the engine refuses (unknown key,
// wrong schema, another repo) is the caller's own, answers 400 and leaves
// every previous value in effect.
func (s *Server) handleProjectImport(w http.ResponseWriter, r *http.Request, _ identity) {
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	var req importRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	got, err := s.eng.ImportProjectHeaders(engine.WithDefaultBranch(r.Context(), req.DefaultBranch), req.RepoURL, req.Content, req.Instructions, req.Roles, req.RoleHeaders, req.Skills, req.Accept, req.RetroAncestors)
	if err != nil {
		if errors.Is(err, engine.ErrInvalidSetting) || errors.Is(err, engine.ErrInvalidRepoURL) {
			writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
			return
		}
		s.writeInternal(w, r, "import the project configuration", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// roleInstructionsRequest is the PUT body's shape: which repo, and the
// text of each role to set as a local override.
type roleInstructionsRequest struct {
	RepoURL string            `json:"repo_url"`
	Roles   map[string]string `json:"roles"`
	// DefaultBranch is the branch a project this call creates records; the
	// engine ignores it for a project that exists. Empty means main.
	DefaultBranch string `json:"default_branch,omitempty"`
}

// handleRoleInstructionsSet sets role instruction texts as local overrides
// (`project set instructions.<role>=…`). Every role is validated before any
// is stored, so a refusal changes nothing.
func (s *Server) handleRoleInstructionsSet(w http.ResponseWriter, r *http.Request, _ identity) {
	if !requireMethod(w, r, http.MethodPut) {
		return
	}
	var req roleInstructionsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	for role, text := range req.Roles {
		if err := engine.ValidateRoleText(role, text); err != nil {
			writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
			return
		}
	}
	for _, role := range engine.RoleKeys {
		text, ok := req.Roles[role]
		if !ok {
			continue
		}
		if _, err := s.eng.SetRoleInstruction(engine.WithDefaultBranch(r.Context(), req.DefaultBranch), req.RepoURL, role, text); err != nil {
			if errors.Is(err, engine.ErrInvalidSetting) {
				writeError(w, http.StatusBadRequest, codeBadRequest, err.Error())
				return
			}
			s.writeInternal(w, r, "set the role instructions", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// SetRoleInstructions sets the roles' instruction texts as local overrides.
func (c *Client) SetRoleInstructions(ctx context.Context, repoURL string, roles map[string]string) error {
	return c.call(ctx, http.MethodPut, "/v1/projects/role-instructions", roleInstructionsRequest{RepoURL: repoURL, Roles: roles, DefaultBranch: c.defaultBranch}, nil)
}

// importRequest is the PUT body's shape: the repo's origin, the file's
// content, and whether the user accepted a first import's replacement of
// hand-set values.
type importRequest struct {
	RepoURL string `json:"repo_url"`
	Content []byte `json:"content"` // base64 on the wire: the hash covers the exact bytes
	Accept  bool   `json:"accept,omitempty"`
	// Instructions is the text of the file project.yaml's instructions_file
	// names, read by the client (§5.9); nil when the file names none.
	Instructions *string `json:"instructions,omitempty"`
	// Roles holds the text of each role file the nested instructions map
	// names, read by the client (§5.9). A role absent is not configured;
	// an empty text is empty by choice.
	Roles map[string]string `json:"roles,omitempty"`
	// RoleHeaders holds, per role, the brigada header (version and digest)
	// its file carried before the client stripped it; optional, so an
	// older client that sends none imports as before.
	RoleHeaders map[string]engine.RoleHeader `json:"role_headers,omitempty"`
	// Skills is every skill the client parsed under skills_dir (§5.10);
	// nil when no skills directory is in play — the file names none and
	// the default .brigada/skills does not exist — and [] for a directory
	// in play that holds none.
	Skills *[]engine.Skill `json:"skills,omitempty"`
	// RetroAncestors answers, per retro commit the store names, whether
	// the working copy's HEAD has it among its ancestors (§14.4); a
	// commit it leaves out counts as absent.
	RetroAncestors engine.RetroAncestors `json:"retro_ancestors,omitempty"`
	// DefaultBranch is the branch a project this call creates records; the
	// engine ignores it for a project that exists. Empty means main.
	DefaultBranch string `json:"default_branch,omitempty"`
}

// ImportProjectConfig sends a project.yaml's content for import. With
// accept false a first import over hand-set values returns them as diffs
// (NeedsConfirm) and changes nothing.
func (c *Client) ImportProjectConfig(ctx context.Context, repoURL string, content []byte, accept bool) (engine.ImportResult, error) {
	return c.ImportProjectConfigWith(ctx, repoURL, content, nil, accept)
}

// ImportProjectConfigWith is ImportProjectConfig for a file that names an
// instructions_file: instructions is the text the client read from it.
func (c *Client) ImportProjectConfigWith(ctx context.Context, repoURL string, content []byte, instructions *string, accept bool) (engine.ImportResult, error) {
	return c.ImportProjectConfigRoles(ctx, repoURL, content, instructions, nil, accept)
}

// ImportProjectConfigRoles is ImportProjectConfigWith for a file whose
// nested instructions map names role files: roles holds the text the
// client read for each (§5.9).
func (c *Client) ImportProjectConfigRoles(ctx context.Context, repoURL string, content []byte, instructions *string, roles map[string]string, accept bool) (engine.ImportResult, error) {
	return c.ImportProjectConfigFull(ctx, repoURL, content, instructions, roles, nil, accept)
}

// ImportProjectConfigFull is ImportProjectConfigRoles for a file that
// names a skills_dir (§5.10): skills, when not nil, is every skill the
// client parsed under it and replaces the project's set; an empty set
// drops them all.
func (c *Client) ImportProjectConfigFull(ctx context.Context, repoURL string, content []byte, instructions *string, roles map[string]string, skills *[]engine.Skill, accept bool) (engine.ImportResult, error) {
	return c.ImportProjectConfigRetro(ctx, repoURL, content, instructions, roles, skills, accept, nil)
}

// ImportProjectConfigRetro is ImportProjectConfigFull with the working
// copy's answer on the retro commits the store names (§14.4): whether
// HEAD has each among its ancestors, so a file still holding the text a
// retro replaced in a working copy without the retro's commit is behind
// it and changes nothing.
func (c *Client) ImportProjectConfigRetro(ctx context.Context, repoURL string, content []byte, instructions *string, roles map[string]string, skills *[]engine.Skill, accept bool, ancestors engine.RetroAncestors) (engine.ImportResult, error) {
	return c.ImportProjectConfigHeaders(ctx, repoURL, content, instructions, roles, nil, skills, accept, ancestors)
}

// ImportProjectConfigHeaders is ImportProjectConfigRetro with the brigada
// header each role file carried, stripped from its text (headers, by role,
// the worker's included): the import records each on its role's row.
func (c *Client) ImportProjectConfigHeaders(ctx context.Context, repoURL string, content []byte, instructions *string, roles map[string]string, headers map[string]engine.RoleHeader, skills *[]engine.Skill, accept bool, ancestors engine.RetroAncestors) (engine.ImportResult, error) {
	var out engine.ImportResult
	req := importRequest{RepoURL: repoURL, Content: content, Accept: accept, Instructions: instructions, Roles: roles, RoleHeaders: headers, Skills: skills, RetroAncestors: ancestors, DefaultBranch: c.defaultBranch}
	if err := c.call(ctx, http.MethodPut, "/v1/projects/import", req, &out); err != nil {
		return engine.ImportResult{}, err
	}
	return out, nil
}

// FileDigests are the client's current digests of the files a project.yaml
// names (§5.9, §5.10), each over the file text without its version header.
type FileDigests struct {
	// Roles maps a role to the digest of its file.
	Roles map[string]string
	// Skills maps a skill name to the digests of its SKILL.md and its tree.
	Skills map[string]engine.SkillFileDigest
}

// StatusWithFileDigests is Status for one project with the client's current
// file digests, so the engine can flag what changed since import. The
// stored snapshots are not touched.
func (c *Client) StatusWithFileDigests(ctx context.Context, project int64, d FileDigests) (Status, error) {
	q := url.Values{"project": {strconv.FormatInt(project, 10)}}
	for role, digest := range d.Roles {
		q.Set("digest_"+role, digest)
	}
	for name, sd := range d.Skills {
		q.Set("skill_"+name, sd.Digest)
		if sd.Tree != "" {
			q.Set("skilltree_"+name, sd.Tree)
		}
	}
	var st Status
	if err := c.call(ctx, http.MethodGet, "/v1/status?"+q.Encode(), nil, &st); err != nil {
		return Status{}, err
	}
	return st, nil
}

// ProjectSettings reads the repo's settings. The API's 404 — the repo has
// no project — comes back as the call's error.
func (c *Client) ProjectSettings(ctx context.Context, repoURL string) (engine.ProjectSettings, error) {
	var out engine.ProjectSettings
	if err := c.call(ctx, http.MethodGet, "/v1/projects/settings?repo="+url.QueryEscape(repoURL), nil, &out); err != nil {
		return engine.ProjectSettings{}, err
	}
	return out, nil
}

// RetroSource renders the source of a role text or a skill a landed
// retro stored as §13.1 shows it, " (retro <commit>)" with the commit
// cut to 12 characters as an import's hash is; "" for any other source,
// whose line stays as it was.
func RetroSource(source, commit string) string {
	if source != engine.SourceRetro {
		return ""
	}
	return " (retro " + shortVersion(commit) + ")"
}
