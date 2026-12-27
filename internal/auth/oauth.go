package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

// OAuth 2.0 for the admin API: the client-credentials grant (RFC 6749 §4.4)
// issues short-lived JWT access tokens (RFC 9068), signed with Ed25519. The
// token's scope is the RBAC grant: a client may ask for any subset of its
// role's scopes, and each admin route checks the one scope it needs.
//
// Every instance that serves the admin API verifies tokens with the same key,
// so a token issued by one instance is accepted by all of them.

// Defaults for the token's issuer and audience claims.
const (
	DefaultIssuer   = "expctl"
	DefaultAudience = "experiments-admin"
	DefaultTokenTTL = 15 * time.Minute
)

// Client is one registered OAuth client: a machine identity (an admin panel
// backend, a script) with one role.
type Client struct {
	// SecretSHA256 is the hex SHA-256 of the client secret. Secrets are long
	// random strings, not passwords, so a fast hash is enough; the file never
	// holds the secret itself.
	SecretSHA256 string `json:"secretSha256"`
	Role         string `json:"role"`
}

// Clients maps client_id -> Client.
type Clients map[string]Client

// LoadClients reads a JSON object of client_id -> {secretSha256, role}.
func LoadClients(path string) (Clients, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Clients
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for id, cl := range c {
		if _, ok := Roles[cl.Role]; !ok {
			return nil, fmt.Errorf("%s: client %q: role must be one of viewer, editor, lifecycle_admin", path, id)
		}
		if h, err := hex.DecodeString(cl.SecretSHA256); err != nil || len(h) != sha256.Size {
			return nil, fmt.Errorf("%s: client %q: secretSha256 must be 64 hex characters", path, id)
		}
	}
	return c, nil
}

// HashSecret is the value to store as secretSha256 for a client secret.
func HashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

// NewSecret returns a random client secret (32 bytes, base64url).
func NewSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// check reports whether secret is the client's secret, in constant time.
func (c Client) check(secret string) bool {
	want, err := hex.DecodeString(c.SecretSHA256)
	if err != nil {
		return false
	}
	got := sha256.Sum256([]byte(secret))
	return subtle.ConstantTimeCompare(want, got[:]) == 1
}

// LoadSigningKey reads an Ed25519 private key in PKCS#8 PEM form.
func LoadSigningKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, fmt.Errorf("%s: no PEM block", path)
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	ek, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s: not an Ed25519 key", path)
	}
	return ek, nil
}

// EncodeSigningKey returns key as PKCS#8 PEM (for `expctl oauth-keygen`).
func EncodeSigningKey(key ed25519.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// claims of an access token.
type claims struct {
	Issuer   string `json:"iss"`
	Subject  string `json:"sub"`
	Audience string `json:"aud"`
	ClientID string `json:"client_id"`
	Scope    string `json:"scope"`
	IssuedAt int64  `json:"iat"`
	Expiry   int64  `json:"exp"`
	ID       string `json:"jti"`
}

// jwtHeader is fixed: the verifier accepts nothing else, so "alg: none" and
// algorithm-confusion tokens are rejected by construction.
var jwtHeader = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"EdDSA","typ":"at+jwt"}`))

// Issuer is the token endpoint.
type Issuer struct {
	Key      ed25519.PrivateKey
	Clients  Clients
	TTL      time.Duration // 0 = DefaultTokenTTL
	Name     string        // iss claim; "" = DefaultIssuer
	Audience string        // aud claim; "" = DefaultAudience
	Now      func() time.Time
}

func (i *Issuer) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

// Mint signs an access token for clientID with the given scopes.
func (i *Issuer) Mint(clientID string, scopes []string) (token string, expiresIn int64, err error) {
	ttl := i.TTL
	if ttl == 0 {
		ttl = DefaultTokenTTL
	}
	jti := make([]byte, 12)
	_, _ = rand.Read(jti)
	now := i.now()
	c := claims{
		Issuer: or(i.Name, DefaultIssuer), Subject: clientID, Audience: or(i.Audience, DefaultAudience),
		ClientID: clientID, Scope: strings.Join(scopes, " "),
		IssuedAt: now.Unix(), Expiry: now.Add(ttl).Unix(), ID: hex.EncodeToString(jti),
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return "", 0, err
	}
	signing := jwtHeader + "." + base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(i.Key, []byte(signing))
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), int64(ttl / time.Second), nil
}

// grant decides the scopes for a token request: all of the role's scopes, or
// the requested subset. A requested scope outside the role is an error.
func grant(role, requested string) ([]string, bool) {
	allowed := Roles[role]
	if strings.TrimSpace(requested) == "" {
		return slices.Clone(allowed), true
	}
	var out []string
	for _, s := range strings.Fields(requested) {
		if !slices.Contains(allowed, s) {
			return nil, false
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, true
}

// ServeHTTP handles POST /oauth/token (grant_type=client_credentials). The
// client authenticates with HTTP Basic (preferred) or client_id and
// client_secret form fields. Errors follow RFC 6749 §5.2.
func (i *Issuer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	fail := func(code int, kind, desc string) {
		if kind == "invalid_client" {
			w.Header().Set("WWW-Authenticate", `Basic realm="expctl"`)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": kind, "error_description": desc})
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		fail(http.StatusBadRequest, "invalid_request", "body must be application/x-www-form-urlencoded")
		return
	}
	if gt := r.PostForm.Get("grant_type"); gt != "client_credentials" {
		fail(http.StatusBadRequest, "unsupported_grant_type", "only client_credentials is supported")
		return
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	cl, ok := i.Clients[id]
	if id == "" || !ok || !cl.check(secret) {
		fail(http.StatusUnauthorized, "invalid_client", "unknown client or wrong secret")
		return
	}
	scopes, ok := grant(cl.Role, r.PostForm.Get("scope"))
	if !ok {
		fail(http.StatusBadRequest, "invalid_scope", "a requested scope is not granted to this client's role")
		return
	}
	tok, exp, err := i.Mint(id, scopes)
	if err != nil {
		fail(http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": tok, "token_type": "Bearer", "expires_in": exp, "scope": strings.Join(scopes, " "),
	})
}

// Verifier checks access tokens on the admin routes. It is the Authenticator
// the API uses.
type Verifier struct {
	Key      ed25519.PublicKey
	Name     string // expected iss; "" = DefaultIssuer
	Audience string // expected aud; "" = DefaultAudience
	Leeway   time.Duration
	Now      func() time.Time
}

// Errors a token can fail with; all of them count as unauthenticated.
var (
	ErrTokenMalformed = fmt.Errorf("%w: malformed access token", ErrUnauthenticated)
	ErrTokenSignature = fmt.Errorf("%w: bad token signature", ErrUnauthenticated)
	ErrTokenExpired   = fmt.Errorf("%w: access token expired", ErrUnauthenticated)
	ErrTokenAudience  = fmt.Errorf("%w: token issuer or audience does not match", ErrUnauthenticated)
)

func (v *Verifier) Authenticate(r *http.Request) (Principal, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return Principal{}, ErrUnauthenticated
	}
	return v.Verify(tok)
}

// Verify checks a token and returns its client and scopes.
func (v *Verifier) Verify(tok string) (Principal, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] != jwtHeader {
		return Principal{}, ErrTokenMalformed
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != ed25519.SignatureSize {
		return Principal{}, ErrTokenMalformed
	}
	if !ed25519.Verify(v.Key, []byte(parts[0]+"."+parts[1]), sig) {
		return Principal{}, ErrTokenSignature
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Principal{}, ErrTokenMalformed
	}
	var c claims
	if err := json.Unmarshal(payload, &c); err != nil || c.Subject == "" {
		return Principal{}, ErrTokenMalformed
	}
	now := time.Now()
	if v.Now != nil {
		now = v.Now()
	}
	if now.After(time.Unix(c.Expiry, 0).Add(v.Leeway)) || now.Add(v.Leeway).Before(time.Unix(c.IssuedAt, 0)) {
		return Principal{}, ErrTokenExpired
	}
	if c.Issuer != or(v.Name, DefaultIssuer) || c.Audience != or(v.Audience, DefaultAudience) {
		return Principal{}, ErrTokenAudience
	}
	p := Principal{Client: c.Subject, Scopes: map[string]bool{}}
	for _, s := range strings.Fields(c.Scope) {
		p.Scopes[s] = true
	}
	return p, nil
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
