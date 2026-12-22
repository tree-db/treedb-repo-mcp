// Package auth provides authentication, session management, RBAC, per-repo/namespace
// ACL grants, and Row-Level Security (RLS) mapping for TreeDB's web application layer.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"treedb.dev/collections"
)

// Role represents a user's global RBAC role.
type Role string

const (
	// RoleViewer grants read-only access to explicitly granted repositories/namespaces.
	RoleViewer Role = "viewer"
	// RoleMember grants read/write access according to repository/namespace ACL grants.
	RoleMember Role = "member"
	// RoleAdmin grants full administrative access including RLS bypass and admin APIs.
	RoleAdmin Role = "admin"
)

// Valid reports whether r is a recognized Role.
func (r Role) Valid() bool {
	switch r {
	case RoleViewer, RoleMember, RoleAdmin:
		return true
	default:
		return false
	}
}

// Rank returns the numeric privilege rank of the role.
func (r Role) Rank() int {
	switch r {
	case RoleViewer:
		return 1
	case RoleMember:
		return 2
	case RoleAdmin:
		return 3
	default:
		return 0
	}
}

// AtLeast reports whether r meets or exceeds min in privilege rank.
func (r Role) AtLeast(min Role) bool {
	if !r.Valid() || !min.Valid() {
		return false
	}
	return r.Rank() >= min.Rank()
}

// AllowsAction reports whether the global role permits performing a given Action
// (subject to ACL grants for non-admin roles).
func (r Role) AllowsAction(a Action) bool {
	switch r {
	case RoleAdmin:
		return a.Valid()
	case RoleMember:
		return a == ActionRead || a == ActionWrite
	case RoleViewer:
		return a == ActionRead
	default:
		return false
	}
}

// Action represents an authorization action on a repository or namespace.
type Action string

const (
	// ActionRead permits reading data.
	ActionRead Action = "read"
	// ActionWrite permits creating, updating, or deleting data.
	ActionWrite Action = "write"
	// ActionAdmin permits administrative operations on a repository or namespace.
	ActionAdmin Action = "admin"
)

// Valid reports whether a is a recognized Action.
func (a Action) Valid() bool {
	switch a {
	case ActionRead, ActionWrite, ActionAdmin:
		return true
	default:
		return false
	}
}

// Covers reports whether action a implies or equals needed.
func (a Action) Covers(needed Action) bool {
	if !a.Valid() || !needed.Valid() {
		return false
	}
	switch a {
	case ActionAdmin:
		return true
	case ActionWrite:
		return needed == ActionRead || needed == ActionWrite
	case ActionRead:
		return needed == ActionRead
	default:
		return false
	}
}

// AuthMethod identifies how a Principal was authenticated.
type AuthMethod string

const (
	// AuthMethodSession indicates authentication via HTTP session cookie.
	AuthMethodSession AuthMethod = "session"
	// AuthMethodToken indicates authentication via Bearer API token.
	AuthMethodToken AuthMethod = "token"
)

// Sentinel errors returned by auth storage, providers, and authorization checks.
var (
	ErrNotFound      = errors.New("auth: not found")
	ErrAlreadyExists = errors.New("auth: already exists")
	ErrUnauthorized  = errors.New("auth: unauthorized")
	ErrForbidden     = errors.New("auth: forbidden")
	ErrExpired       = errors.New("auth: expired")
	ErrRevoked       = errors.New("auth: revoked")
	ErrInvalidInput  = errors.New("auth: invalid input")
	ErrCSRFInvalid   = errors.New("auth: invalid or missing CSRF token")
)

// User represents a registered user account.
type User struct {
	ID             string    `json:"id"`
	Email          string    `json:"email"`
	DisplayName    string    `json:"display_name,omitempty"`
	TenantID       string    `json:"tenant_id,omitempty"`
	Provider       string    `json:"provider"`
	ProviderUserID string    `json:"provider_user_id"`
	Role           Role      `json:"role"`
	Disabled       bool      `json:"disabled,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// ACLGrant represents a scoped repository/namespace permission granted to a user.
type ACLGrant struct {
	ID        string     `json:"id"`
	UserID    string     `json:"user_id"`
	Repo      string     `json:"repo"`                // "owner/repo" or "*"
	Namespace string     `json:"namespace,omitempty"` // optional namespace or "*" (empty means all in repo)
	Action    Action     `json:"action"`              // read, write, admin
	CreatedBy string     `json:"created_by,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// IsExpired reports whether the grant has expired as of now.
func (g ACLGrant) IsExpired(now time.Time) bool {
	return g.ExpiresAt != nil && !now.Before(*g.ExpiresAt)
}

// Matches reports whether this grant authorizes action on repo/namespace.
func (g ACLGrant) Matches(repo, namespace string, action Action, now time.Time) bool {
	if g.IsExpired(now) {
		return false
	}
	if !g.Action.Covers(action) {
		return false
	}
	if !matchPattern(g.Repo, repo) {
		return false
	}
	if g.Namespace != "" && g.Namespace != "*" {
		if !matchPattern(g.Namespace, namespace) {
			return false
		}
	}
	return true
}

func matchPattern(pattern, value string) bool {
	if pattern == "*" {
		return true
	}
	if pattern == "" || value == "" {
		return false
	}
	if strings.HasSuffix(pattern, "/*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(value, prefix)
	}
	return pattern == value
}

// Principal represents an authenticated caller attached to a request context.
type Principal struct {
	UserID      string     `json:"user_id"`
	Email       string     `json:"email"`
	DisplayName string     `json:"display_name,omitempty"`
	Role        Role       `json:"role"`
	TenantID    string     `json:"tenant_id,omitempty"`
	Grants      []ACLGrant `json:"grants,omitempty"`
	AuthMethod  AuthMethod `json:"auth_method"`
	SessionID   string     `json:"session_id,omitempty"`
	TokenID     string     `json:"token_id,omitempty"`
	TokenScopes []string   `json:"token_scopes,omitempty"`
	TokenRepos  []string   `json:"token_repos,omitempty"`
}

// HasRole reports whether p meets or exceeds the required Role.
func (p Principal) HasRole(min Role) bool {
	return p.Role.AtLeast(min)
}

// allowsRLSBypass reports whether p may bypass Row-Level Security policies.
// Only non-token admin principals may bypass RLS; bearer tokens (and any
// principal carrying token constraints) are always subject to RLS.
func (p Principal) allowsRLSBypass() bool {
	return p.Role == RoleAdmin &&
		p.AuthMethod != AuthMethodToken &&
		p.TokenID == "" &&
		len(p.TokenScopes) == 0 &&
		len(p.TokenRepos) == 0
}

// ToCollectionsPrincipal converts p into a treedb.dev/collections Principal
// for engine-level Row-Level Security enforcement.
func (p Principal) ToCollectionsPrincipal() collections.Principal {
	var roles []string
	if p.Role.Valid() {
		roles = []string{string(p.Role)}
	}
	return collections.Principal{
		TenantID:    p.TenantID,
		SubjectID:   p.UserID,
		Roles:       roles,
		AllowBypass: p.allowsRLSBypass(),
	}
}

// Session represents a server-side authenticated user session.
// Only the SHA-256 hash of the raw session token is persisted.
type Session struct {
	ID        string     `json:"id"`
	UserID    string     `json:"user_id"`
	TokenHash string     `json:"-"`
	CSRFToken string     `json:"-"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	UserAgent string     `json:"user_agent,omitempty"`
	IPAddress string     `json:"ip_address,omitempty"`
}

// IsActive reports whether the session is neither revoked nor expired as of now.
func (s Session) IsActive(now time.Time) bool {
	if s.RevokedAt != nil {
		return false
	}
	return now.Before(s.ExpiresAt)
}

// APIToken represents a scoped, revocable bearer token for API/MCP clients.
// Only the SHA-256 hash of the raw token is persisted.
type APIToken struct {
	ID         string     `json:"id"`
	UserID     string     `json:"user_id"`
	Name       string     `json:"name"`
	TokenHash  string     `json:"-"`
	Prefix     string     `json:"prefix"`
	Scopes     []string   `json:"scopes,omitempty"`
	Repos      []string   `json:"repos,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

// IsActive reports whether the token is neither revoked nor expired as of now.
func (t APIToken) IsActive(now time.Time) bool {
	if t.RevokedAt != nil {
		return false
	}
	if t.ExpiresAt != nil && !now.Before(*t.ExpiresAt) {
		return false
	}
	return true
}

// AuditEvent records a security-relevant action in the append-only audit log.
type AuditEvent struct {
	ID         string            `json:"id"`
	Timestamp  time.Time         `json:"timestamp"`
	ActorID    string            `json:"actor_id,omitempty"`
	ActorEmail string            `json:"actor_email,omitempty"`
	Action     string            `json:"action"`
	TargetType string            `json:"target_type,omitempty"`
	TargetID   string            `json:"target_id,omitempty"`
	Outcome    string            `json:"outcome"`
	RemoteAddr string            `json:"remote_addr,omitempty"`
	Details    map[string]string `json:"details,omitempty"`
}

// HashToken returns the lowercase hex-encoded SHA-256 digest of raw.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ConstantTimeEqualHash compares two hex hashes or secret strings in constant time.
func ConstantTimeEqualHash(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// GenerateOpaqueToken generates a cryptographically random base64url token
// (without padding) using numBytes of entropy.
func GenerateOpaqueToken(numBytes int) (string, error) {
	if numBytes <= 0 {
		numBytes = 32
	}
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// GenerateID generates a random hex identifier with the given prefix.
func GenerateID(prefix string) (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	if prefix == "" {
		return hex.EncodeToString(buf), nil
	}
	return prefix + "_" + hex.EncodeToString(buf), nil
}
