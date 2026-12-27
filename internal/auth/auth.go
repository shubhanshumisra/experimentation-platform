// Package auth is the admin API's role-based access control over OAuth 2.0.
// Roles and their scopes are defined once (Roles). A client (an admin panel
// backend, a script) is registered with one role; it exchanges its client ID
// and secret for a short-lived access token at POST /oauth/token (the
// client-credentials grant), and the token carries its scopes. Every admin
// route checks the one scope it needs. Neither clients nor keys are stored in
// the database: they come from files mounted at start-up (secrets in
// production). See oauth.go.
package auth

import (
	"errors"
	"net/http"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
)

// Scopes of the admin API.
const (
	ScopeRead  = "experiments.read"  // list experiments, read history
	ScopeWrite = "experiments.write" // register, edit while ready, cancel
	ScopeStart = "experiments.start" // start: the first moment users are affected
	ScopeArms  = "experiments.arms"  // change an arm's behaviour, pause, resume, reshuffle
	ScopeScale = "experiments.scale" // scale, graduate
	ScopeKill  = "experiments.kill"  // kill
)

// Roles maps each role to its scopes. Each role includes the ones below it.
var Roles = map[string][]string{
	"viewer":          {ScopeRead},
	"editor":          {ScopeRead, ScopeWrite, ScopeStart},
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
