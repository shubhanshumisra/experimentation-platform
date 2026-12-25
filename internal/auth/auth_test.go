package auth

import (
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	// Editors register and cancel but cannot affect users: start needs an admin.
	if !has("editor", ScopeFor(assign.ActRegister)) || has("editor", ScopeFor(assign.ActStart)) ||
		has("editor", ScopeFor(assign.ActKill)) || has("viewer", ScopeWrite) {
		t.Fatalf("role table wrong: %v", Roles)
	}
}

func TestGateway(t *testing.T) {
	r := httptest.NewRequest("GET", "/admin/experiments", nil)
	if _, err := (Gateway{}).Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("no headers: %v", err)
	}
	r.Header.Set(HeaderClient, "admin-lifecycle")
	r.Header.Set(HeaderScopes, "experiments.read experiments.kill")
	p, err := (Gateway{}).Authenticate(r)
	if err != nil || p.Client != "admin-lifecycle" || !p.Has(ScopeKill) || p.Has(ScopeScale) {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	os.WriteFile(path, []byte(`{"tok-ed":{"client":"panel-editor","role":"editor"}}`), 0o600)
	tk, err := LoadTokens(path)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer tok-ed")
	p, err := tk.Authenticate(r)
	if err != nil || p.Client != "panel-editor" || !p.Has(ScopeWrite) || p.Has(ScopeStart) {
		t.Fatalf("%+v %v", p, err)
	}
	r.Header.Set("Authorization", "Bearer wrong")
	if _, err := tk.Authenticate(r); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("unknown token accepted")
	}
	os.WriteFile(path, []byte(`{"t":{"client":"c","role":"superuser"}}`), 0o600)
	if _, err := LoadTokens(path); err == nil {
		t.Fatal("unknown role accepted")
	}
}
