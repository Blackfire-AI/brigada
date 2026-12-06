package store

import "testing"

// TestRoleImportHeaderMigrationKeepsRows builds the store of a binary that
// predates 0102_role_import_header — an imported role row — and opens it
// with this binary: the row keeps its text and records no header, and a
// header can be recorded afterwards.
func TestRoleImportHeaderMigrationKeepsRows(t *testing.T) {
	path, db := buildBefore(t, "role_import_header", 101)
	project := insertProject(t, db)
	exec(t, db, `INSERT INTO role_instructions (project_id, role, text, source, settings_version, digest, updated_at)
		VALUES (?, 'reviewer', 'old text', 'imported', 'h', 'd', '2026-01-01T00:00:00Z')`, project)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, path)
	got := queryString(t, s.db, `SELECT text || '|' || coalesce(header_version, 'null') || '|' || coalesce(header_digest, 'null')
		FROM role_instructions WHERE project_id = ? AND role = 'reviewer'`, project)
	if got != "old text|null|null" {
		t.Errorf("old row = %q, want its text and no recorded header", got)
	}
	exec(t, s.db, `UPDATE role_instructions SET header_version = '1.6.0', header_digest = 'abc' WHERE project_id = ?`, project)
}
