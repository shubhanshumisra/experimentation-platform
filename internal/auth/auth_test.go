package auth

import (
	"testing"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
)

func TestEveryActionHasAScopeAndRolesAreNested(t *testing.T) {
	for _, a := range assign.Actions {
		s := ScopeFor(a)
		found := false
		for _, x := range Roles["lifecycle_admin"] {
			found = found || x == s
		}
		if !found {
			t.Errorf("action %s needs %q, which no role grants", a, s)
		}
	}
	has := func(role, scope string) bool {
		for _, x := range Roles[role] {
			if x == scope {
				return true
			}
		}
		return false
	}
	// Editors register, start and cancel; changing a live experiment (arms,
	// pause, resume, scale, graduate, kill) needs a lifecycle admin.
	if !has("editor", ScopeFor(assign.ActRegister)) || !has("editor", ScopeFor(assign.ActStart)) ||
		has("editor", ScopeFor(assign.ActPause)) || has("editor", ScopeFor(assign.ActScale)) ||
		has("editor", ScopeFor(assign.ActKill)) || has("viewer", ScopeWrite) {
		t.Fatalf("role table wrong: %v", Roles)
	}
}
