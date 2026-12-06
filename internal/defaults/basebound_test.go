package defaults

import "testing"

// MaxBaseBytes is the bound of each shipped base (design §5.9 'Bounds'):
// a role on base: default carries its role's default ahead of the
// project's rules, on top of the project's own per-prompt budget, so the
// binary holds each base to the per-file bound a project's rules get.
const MaxBaseBytes = 8192

// TestBaseBound: every shipped role text, the base a role on base:
// default builds on, is at most MaxBaseBytes, so a project's own budget
// is never spent on brigada's text.
func TestBaseBound(t *testing.T) {
	if len(Roles) != 4 {
		t.Fatalf("Roles = %v, want the four roles", Roles)
	}
	for _, role := range Roles {
		text, err := LiveRoleText(role)
		if err != nil {
			t.Fatalf("LiveRoleText(%q): %v", role, err)
		}
		if text == "" {
			t.Errorf("the %s base is empty", role)
		}
		if n := len(text); n > MaxBaseBytes {
			t.Errorf("the %s base is %d bytes, over the %d byte bound of a shipped base", role, n, MaxBaseBytes)
		}
	}
}
