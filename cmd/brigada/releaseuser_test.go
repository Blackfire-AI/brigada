package main

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Blackfire-AI/brigada/internal/engine"
	"github.com/Blackfire-AI/brigada/internal/mcp"
)

// releaseUserJobFacts are the fields of one job row the release flow checks.
type releaseUserJobFacts struct {
	id       int64
	kind     string
	status   string
	attempts int64
	taskID   int64
	phase    string
	rel      int64
}

// releaseUserJobs reads every job row with its release payload's release
// and phase.
func releaseUserJobs(t *testing.T, g *gateCLI) []releaseUserJobFacts {
	t.Helper()
	var out []releaseUserJobFacts
	err := g.st.View(t.Context(), func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT id, kind, status, attempts, COALESCE(task_id, 0), prompt FROM jobs ORDER BY id")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var j releaseUserJobFacts
			var prompt string
			if err := rows.Scan(&j.id, &j.kind, &j.status, &j.attempts, &j.taskID, &prompt); err != nil {
				return err
			}
			var p struct {
				Release int64  `json:"release"`
				Phase   string `json:"phase"`
			}
			_ = json.Unmarshal([]byte(prompt), &p)
			j.rel, j.phase = p.Release, p.Phase
			out = append(out, j)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("read jobs: %v", err)
	}
	return out
}

func releaseUserCount(g *gateCLI, query string) int {
	g.t.Helper()
	var n int
	if err := g.st.View(g.t.Context(), func(tx *sql.Tx) error { return tx.QueryRow(query).Scan(&n) }); err != nil {
		g.t.Fatalf("query %q: %v", query, err)
	}
	return n
}

func releaseUserEventKinds(t *testing.T, g *gateCLI) []string {
	t.Helper()
	var kinds []string
	if err := g.st.View(t.Context(), func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT kind FROM events WHERE kind LIKE 'release_%' ORDER BY id")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				return err
			}
			kinds = append(kinds, k)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("read release events: %v", err)
	}
	return kinds
}

// TestReleaseUserDecisionContract pins the retained decision contract of
// releasedecide.go through the release CLI against an in-process engine:
// a non-held release refuses the verb with nothing written; approve
// answers pushing, queues the release push and settles nothing (even with
// after_release set); reject answers settled (rejected) and records
// release_rejected followed by release_settled. Both keep the row marked
// as the user's own request with no role requester fields.
func TestReleaseUserDecisionContract(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, verb := range []string{"approve", "reject"} {
		t.Run(verb, func(t *testing.T) {
			g := releaseCLI(t)
			g.exec(`UPDATE projects SET settings = '{"gate_release":"ask","land_target":"staging","tracker":"none","after_release":"touch after-release-ran"}'`)

			code, out, errs := g.cli("release", "request", "--repo", gateRepo, sha)
			if code != 0 || out != "release 1: requested\n" {
				t.Fatalf("release request: exit %d, stdout %q, stderr %q", code, out, errs)
			}
			// The other verb's refusal on a requested release writes no
			// events and queues no push either.
			other := "approve"
			if verb == "approve" {
				other = "reject"
			}
			if code, _, errs := g.cli("release", other, "1"); code != 1 || !strings.Contains(errs, "release 1 is not held: it is requested") {
				t.Fatalf("%s of a requested release: exit %d, stderr %q", other, code, errs)
			}
			if n := releaseUserCount(g, "SELECT COUNT(*) FROM jobs"); n != 1 {
				t.Fatalf("jobs after the refused decision = %d, want only the request's merge job", n)
			}

			g.exec("UPDATE releases SET state = 'held'")
			code, out, errs = g.cli("release", verb, "1")
			if verb == "approve" {
				if code != 0 || out != "release 1: pushing\n" {
					t.Fatalf("approve: exit %d, stdout %q, stderr %q", code, out, errs)
				}
				if n := releaseUserCount(g, `SELECT COUNT(*) FROM releases WHERE id = 1 AND state = 'pushing' AND outcome = ''
					AND settled_at IS NULL AND approved_gate = 'ask' AND push_job IS NOT NULL AND after_release_job IS NULL
					AND after_release = '' AND candidate_commit = '' AND candidate_branch = '' AND push_unclear = 0
					AND requester = 'user' AND requester_role_id IS NULL AND requester_address = ''`); n != 1 {
					t.Error("the approved release row does not show a pushing, unsettled user release with its gate recorded")
				}
				if got := releaseUserEventKinds(t, g); !slices.Equal(got, []string{"release_requested", "release_approved"}) {
					t.Errorf("release events = %v, want [release_requested release_approved]", got)
				}
				jobs := releaseUserJobs(t, g)
				var mergeCancelled, pushQueued bool
				for _, j := range jobs {
					if j.kind != "release" || j.taskID != 0 || j.attempts != 0 || j.rel != 1 {
						t.Errorf("unexpected job %+v in the release flow", j)
					}
					switch j.phase {
					case "merge":
						mergeCancelled = j.status == "cancelled"
					case "push":
						pushQueued = j.status == "queued"
					default:
						t.Errorf("unexpected release job phase %q (job %d)", j.phase, j.id)
					}
				}
				if len(jobs) != 2 || !mergeCancelled || !pushQueued {
					t.Errorf("jobs = %+v, want the merge job replaced and exactly one queued push job", jobs)
				}
				if n := releaseUserCount(g, "SELECT COUNT(*) FROM artifacts"); n != 0 {
					t.Errorf("artifacts rows = %d, want none", n)
				}
				return
			}

			if code != 0 || out != "release 1: settled (rejected)\n" {
				t.Fatalf("reject: exit %d, stdout %q, stderr %q", code, out, errs)
			}
			if n := releaseUserCount(g, `SELECT COUNT(*) FROM releases WHERE id = 1 AND state = 'settled' AND outcome = 'rejected'
				AND reason = 'rejected by the user' AND settled_at IS NOT NULL AND approved_gate IS NULL AND push_job IS NULL
				AND after_release_job IS NULL AND after_release = '' AND push_unclear = 0
				AND requester = 'user' AND requester_role_id IS NULL AND requester_address = ''`); n != 1 {
				t.Error("the rejected release row is not kept as settled with outcome rejected")
			}
			if got := releaseUserEventKinds(t, g); !slices.Equal(got, []string{"release_requested", "release_rejected", "release_settled"}) {
				t.Errorf("release events = %v, want release_rejected followed by release_settled", got)
			}
			var payload string
			if err := g.st.View(t.Context(), func(tx *sql.Tx) error {
				return tx.QueryRow("SELECT payload FROM events WHERE kind = 'release_settled'").Scan(&payload)
			}); err != nil {
				t.Fatalf("read release_settled payload: %v", err)
			}
			var p struct {
				Caller  string `json:"caller"`
				Outcome string `json:"outcome"`
				Reason  string `json:"reason"`
				SHA     string `json:"sha"`
			}
			if err := json.Unmarshal([]byte(payload), &p); err != nil {
				t.Fatal(err)
			}
			if p.Caller != "user" || p.Outcome != "rejected" || p.Reason != "rejected by the user" || p.SHA != sha {
				t.Errorf("release_settled payload = %+v", p)
			}
			jobs := releaseUserJobs(t, g)
			if len(jobs) != 1 || jobs[0].phase != "merge" || jobs[0].attempts != 0 || jobs[0].status != "queued" {
				t.Errorf("jobs after reject = %+v, want only the never-leased merge job and no push or after job", jobs)
			}
			if n := releaseUserCount(g, "SELECT COUNT(*) FROM artifacts"); n != 0 {
				t.Errorf("artifacts rows = %d, want none", n)
			}
		})
	}
}

// TestReleaseSurfacesExcludeRolesAndDelivery pins the user-only release
// command set and the absence of role requester and delivery.request /
// delivery.approve tool and setting surfaces.
func TestReleaseSurfacesExcludeRolesAndDelivery(t *testing.T) {
	var sub []string
	for name := range releaseCommands {
		sub = append(sub, name)
	}
	slices.Sort(sub)
	if !slices.Equal(sub, []string{"approve", "reject", "request"}) {
		t.Errorf("release subcommands = %v, want [approve reject request]", sub)
	}
	if _, ok := commands["release"]; !ok {
		t.Error("brigada release is missing from the CLI command table")
	}
	for name := range commands {
		if strings.Contains(name, "delivery") {
			t.Errorf("CLI command %q names delivery, a removed role surface", name)
		}
	}

	var toolNames []string
	toolNames = append(toolNames, mcp.ToolNames()...)
	for _, offer := range [][]mcp.Tool{mcp.ClientTools, mcp.CoordinatorTools} {
		for _, tool := range offer {
			toolNames = append(toolNames, tool.Name)
		}
	}
	for _, name := range toolNames {
		if strings.Contains(name, "delivery") || strings.Contains(name, "release") {
			t.Errorf("MCP tool %q exposes a delivery or release surface to an agent", name)
		}
	}

	for _, key := range []string{"requester_approval_rules", "release_notify"} {
		err := engine.ValidateSettingSet(key)
		if err == nil || !strings.Contains(err.Error(), "company roles were removed") {
			t.Errorf("ValidateSettingSet(%q) = %v, want a company-role removal refusal", key, err)
		}
	}
}
