package api

import (
	"context"
	"net/http"
)

// whoamiResponse is who the caller is (§12.1): its kind — the token's
// role: foreman, client or admin — its name and project. It carries no
// secret.
type whoamiResponse struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	ProjectID int64  `json:"project_id,omitempty"`
}

// handleWhoami answers who the caller is: what the MCP bridge reads to
// tell a foreman and a client apart.
func (s *Server) handleWhoami(w http.ResponseWriter, r *http.Request, id identity) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	writeJSON(w, http.StatusOK, whoamiResponse{Kind: id.role, Name: id.name, ProjectID: id.project})
}

// Whoami is who the caller is (§12.1), as the client reads it: the
// token's kind — foreman, client or admin — its name and project.
type Whoami struct {
	Kind      string
	Name      string
	ProjectID int64
}

// Whoami asks the engine who the client's token is.
func (c *Client) Whoami(ctx context.Context) (Whoami, error) {
	var out whoamiResponse
	if err := c.call(ctx, http.MethodGet, "/v1/whoami", nil, &out); err != nil {
		return Whoami{}, err
	}
	return Whoami{Kind: out.Kind, Name: out.Name, ProjectID: out.ProjectID}, nil
}
