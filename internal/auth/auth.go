// Package auth is the backend half of the admin API's role-based access
// control. Roles and their scopes are defined once (Roles); in production
// they live in Apigee as API products, each granting the OAuth scopes of one
// role. Apigee checks the scope on every admin path, then forwards the
// verified scopes and the calling app to the backend, which checks again
// here. Neither the roles nor the grants are stored in our database.
package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
)

// OAuth scopes of the admin API.
const (
	ScopeRead  = "experiments.read"  // list experiments, read history
	ScopeWrite = "experiments.write" // register, edit while ready, cancel
	ScopeStart = "experiments.start" // start: the first moment users are affected
	ScopeArms  = "experiments.arms"  // change an arm's behaviour, pause, resume, reshuffle
	ScopeScale = "experiments.scale" // scale, graduate
	ScopeKill  = "experiments.kill"  // kill
)

// Roles maps each role to its scopes. gateway/scripts/3-setup-products.ps1
// creates one Apigee API product per role with exactly these scopes.
var Roles = map[string][]string{
	"viewer":          {ScopeRead},
	"editor":          {ScopeRead, ScopeWrite},
	"lifecycle_admin": {ScopeRead, ScopeWrite, ScopeStart, ScopeArms, ScopeScale, ScopeKill},
}

// ScopeFor is the scope an action needs.
func ScopeFor(a assign.Action) string {
	switch a {
	case assign.ActRegister, assign.ActEdit, assign.ActCancel:
		return ScopeWrite
	case assign.ActStart:
		return ScopeStart
	case assign.ActSetArm, assign.ActPause, assign.ActResume, assign.ActReshuffle:
		return ScopeArms
	case assign.ActScale, assign.ActGraduate:
		return ScopeScale
	case assign.ActKill:
		return ScopeKill
	}
	return "experiments.unknown" // no role has it
}

// Principal is an authenticated caller.
type Principal struct {
	Client string          // recorded as the actor in the change history
	Scopes map[string]bool // granted scopes
}

// Has reports whether p was granted scope.
func (p Principal) Has(scope string) bool { return p.Scopes[scope] }

// ErrUnauthenticated means no valid identity came with the request.
var ErrUnauthenticated = errors.New("missing or invalid credentials")

// Authenticator turns a request into a Principal.
type Authenticator interface {
	Authenticate(r *http.Request) (Principal, error)
}

// Headers set by Apigee after it verifies the token. The proxy removes any
// client-sent copies first (AM-StripCredentials).
const (
	HeaderClient = "X-Client-App"
	HeaderScopes = "X-Scopes"
)

// Gateway trusts the identity Apigee forwards. Use it only when the backend
// is reachable through Apigee alone (Cloud Run accepts only the proxy's
// Google ID token), or anyone could send these headers.
type Gateway struct{}

func (Gateway) Authenticate(r *http.Request) (Principal, error) {
	client := r.Header.Get(HeaderClient)
	scopes := r.Header.Get(HeaderScopes)
	if client == "" || scopes == "" {
		return Principal{}, ErrUnauthenticated
	}
	p := Principal{Client: client, Scopes: map[string]bool{}}
	for _, s := range strings.Fields(scopes) {
		p.Scopes[s] = true
	}
	return p, nil
}

// TokenGrant is one entry of a local tokens file.
type TokenGrant struct {
	Client string `json:"client"`
	Role   string `json:"role"`
}

// Tokens authenticates "Authorization: Bearer <token>" against a fixed map,
// for running the admin API without Apigee (local development, tests).
type Tokens map[string]TokenGrant

// LoadTokens reads a JSON object of token -> {client, role}.
func LoadTokens(path string) (Tokens, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var t Tokens
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for tok, g := range t {
		if _, ok := Roles[g.Role]; !ok || g.Client == "" {
			return nil, fmt.Errorf("%s: token %.4s...: needs a client and one of the roles viewer, editor, lifecycle_admin", path, tok)
		}
	}
	return t, nil
}

func (t Tokens) Authenticate(r *http.Request) (Principal, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	g, ok := t[tok]
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	p := Principal{Client: g.Client, Scopes: map[string]bool{}}
	for _, s := range Roles[g.Role] {
		p.Scopes[s] = true
	}
	return p, nil
}
