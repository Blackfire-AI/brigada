package engine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// releaseCIUnreadable is why the engine can read no CI status of a
// project's candidate commit (07-review.md, "The release job"), nil when
// it can: the forge is a Gitea-compatible one, whose tracker names its
// base URL. Each reason says what to set instead, as trackerRefusal does
// for issue reads.
func releaseCIUnreadable(kind string, onGitHub bool) error {
	switch {
	case kind == TrackerNone:
		return fmt.Errorf("the project's %s setting is %s, so no forge is read; set it to %s with %s to read CI (brigada project set %s=%s %s=https://host)",
			SettingTracker, TrackerNone, TrackerGitea, SettingTrackerURL, SettingTracker, TrackerGitea, SettingTrackerURL)
	case kind == TrackerGitHub:
		return fmt.Errorf("the project's %s setting is %s, and reading CI from GitHub is not built; only a %s tracker is read",
			SettingTracker, TrackerGitHub, TrackerGitea)
	case kind == "" && onGitHub:
		return fmt.Errorf("the project sets no %s and its repository is on github.com, and reading CI from GitHub is not built; only a %s tracker is read",
			SettingTracker, TrackerGitea)
	case kind == "":
		return fmt.Errorf("the repository is not on GitHub and the project sets no %s; name its forge to read CI (brigada project set %s=%s %s=https://host)",
			SettingTracker, SettingTracker, TrackerGitea, SettingTrackerURL)
	}
	return nil
}

// projectReleaseGateTx reads the project's stored gate_release, "" when
// unset (projectApprovalTx answers the gate in force), and whether its CI can be read; the reason when it cannot.
func projectReleaseGateTx(tx *sql.Tx, project int64) (gate string, unreadable error, err error) {
	var raw string
	if err := tx.QueryRow("SELECT settings FROM projects WHERE id = ?", project).Scan(&raw); err != nil {
		return "", nil, fmt.Errorf("read the settings of project %d: %w", project, err)
	}
	if raw != "" {
		var present map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &present); err != nil {
			return "", nil, fmt.Errorf("parse the settings of project %d: %w", project, err)
		}
		gate, _ = rawString(present[SettingGateRelease])
	}
	t, err := projectTrackerTx(tx, project)
	if err != nil {
		return "", nil, err
	}
	var repo string
	if err := tx.QueryRow("SELECT repo_url FROM projects WHERE id = ?", project).Scan(&repo); err != nil {
		return "", nil, fmt.Errorf("read the repository of project %d: %w", project, err)
	}
	return gate, releaseCIUnreadable(t.Kind, repoOnGitHub(repo)), nil
}

// releaseGateRefusalTx refuses a settings call that sets gate_release to
// auto or ask while CI cannot be read, judged on the row as the call has
// written it, so one call may set the tracker and the gate together. The
// caller's transaction rolls the call back; never is always accepted.
func releaseGateRefusalTx(tx *sql.Tx, project int64, values map[string]string) error {
	v, ok := values[SettingGateRelease]
	if !ok {
		return nil
	}
	if v = strings.TrimSpace(v); v != GateAuto && v != GateAsk {
		return nil
	}
	_, why, err := projectReleaseGateTx(tx, project)
	if err != nil || why == nil {
		return err
	}
	return fmt.Errorf("%w: %s %s is refused: CI cannot be read: %v; %s %s is always accepted",
		ErrInvalidSetting, SettingGateRelease, v, why, SettingGateRelease, GateNever)
}

// releaseCIWarningTx is the warning a change of tracker earns that
// leaves gate_release auto or ask with no CI to read. The change is
// applied; empty otherwise.
func releaseCIWarningTx(tx *sql.Tx, project int64) (string, error) {
	gate, why, err := projectReleaseGateTx(tx, project)
	if err != nil || why == nil || (gate != GateAuto && gate != GateAsk) {
		return "", err
	}
	return fmt.Sprintf("%s is %s but CI cannot be read: %v; a release will not get green CI until the tracker is fixed or %s is set to %s",
		SettingGateRelease, gate, why, SettingGateRelease, GateNever), nil
}
