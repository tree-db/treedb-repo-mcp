package auth

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"treedb.dev/collections"
)

const (
	// DefaultRepoField is the JSON field name used to scope documents to a repository.
	DefaultRepoField = "repo"
	// DefaultNamespaceField is the JSON field name used to scope documents to a namespace.
	DefaultNamespaceField = "namespace"
)

// RLSScope captures a caller's resolved authorization state at a point in time
// and translates it into treedb.dev/collections Row-Level Security predicates.
type RLSScope struct {
	TenantID       string
	SubjectID      string
	Role           Role
	AllowBypass    bool
	AuthMethod     AuthMethod
	TenantField    string
	RepoField      string
	NamespaceField string
	Grants         []ACLGrant
	TokenScopes    []string
	TokenRepos     []string
	EvaluatedAt    time.Time
}

// NewRLSScope constructs an RLSScope from an authenticated Principal using
// treedb.dev/collections default RLS field conventions.
func NewRLSScope(p Principal, now time.Time) RLSScope {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	activeGrants := make([]ACLGrant, 0, len(p.Grants))
	for _, g := range p.Grants {
		if !g.IsExpired(now) {
			activeGrants = append(activeGrants, g)
		}
	}
	return RLSScope{
		TenantID:       p.TenantID,
		SubjectID:      p.UserID,
		Role:           p.Role,
		AllowBypass:    p.allowsRLSBypass(),
		AuthMethod:     p.AuthMethod,
		TenantField:    collections.DefaultRLSTenantField,
		RepoField:      DefaultRepoField,
		NamespaceField: DefaultNamespaceField,
		Grants:         activeGrants,
		TokenScopes:    cloneStrings(p.TokenScopes),
		TokenRepos:     cloneStrings(p.TokenRepos),
		EvaluatedAt:    now,
	}
}

// WithFields returns a copy of s with custom JSON document field names.
func (s RLSScope) WithFields(tenantField, repoField, namespaceField string) RLSScope {
	if tenantField != "" {
		s.TenantField = tenantField
	}
	if repoField != "" {
		s.RepoField = repoField
	}
	if namespaceField != "" {
		s.NamespaceField = namespaceField
	}
	return s
}

func (s RLSScope) effectiveTenantField() string {
	if s.TenantField == "" {
		return collections.DefaultRLSTenantField
	}
	return s.TenantField
}

func (s RLSScope) effectiveRepoField() string {
	if s.RepoField == "" {
		return DefaultRepoField
	}
	return s.RepoField
}

func (s RLSScope) effectiveNamespaceField() string {
	if s.NamespaceField == "" {
		return DefaultNamespaceField
	}
	return s.NamespaceField
}

// ToCollectionsPrincipal converts this scope into a treedb.dev/collections Principal.
func (s RLSScope) ToCollectionsPrincipal() collections.Principal {
	var roles []string
	if s.Role.Valid() {
		roles = []string{string(s.Role)}
	}
	return collections.Principal{
		TenantID:    s.TenantID,
		SubjectID:   s.SubjectID,
		Roles:       roles,
		AllowBypass: s.AllowBypass,
	}
}

// CanAccess reports whether this scope authorizes action on (repo, namespace).
// It enforces global role caps, explicit ACL grants, and (for API tokens)
// token scope and repo allowlists.
func (s RLSScope) CanAccess(repo, namespace string, action Action) bool {
	if !s.Role.Valid() || !action.Valid() {
		return false
	}
	// Global role cap: viewers can never write/admin; members cannot admin.
	if !s.Role.AllowsAction(action) {
		return false
	}
	// API tokens are additionally bounded by their declared scopes and repo allowlist.
	if s.AuthMethod == AuthMethodToken {
		if !tokenScopesAllow(s.TokenScopes, action) {
			return false
		}
		if len(s.TokenRepos) > 0 && !repoInAllowlist(s.TokenRepos, repo) {
			return false
		}
	}
	// Admins have full access once token constraints pass.
	if s.Role == RoleAdmin {
		return true
	}
	// Non-admins require a matching non-expired ACL grant.
	for _, g := range s.Grants {
		if g.Matches(repo, namespace, action, s.EvaluatedAt) {
			return true
		}
	}
	return false
}

func tokenScopesAllow(scopes []string, action Action) bool {
	if len(scopes) == 0 {
		// Fail closed: an API token with no scopes authorizes nothing.
		return false
	}
	for _, raw := range scopes {
		sc := strings.ToLower(strings.TrimSpace(raw))
		switch sc {
		case "admin", "*":
			return true
		case "write", "repo:write":
			if action == ActionRead || action == ActionWrite {
				return true
			}
		case "read", "repo:read":
			if action == ActionRead {
				return true
			}
		}
	}
	return false
}

func repoInAllowlist(allowlist []string, repo string) bool {
	for _, pattern := range allowlist {
		if matchPattern(strings.TrimSpace(pattern), repo) {
			return true
		}
	}
	return false
}

// FilterRepos returns only the repositories from repos that this scope can
// access for action.
func (s RLSScope) FilterRepos(repos []string, action Action) []string {
	var out []string
	for _, repo := range repos {
		if s.CanAccess(repo, "", action) {
			out = append(out, repo)
		}
	}
	return out
}

// CanReadDoc evaluates whether this scope may read a JSON document under RLS.
func (s RLSScope) CanReadDoc(doc []byte) (bool, error) {
	if s.AllowBypass {
		return true, nil
	}
	if s.SubjectID == "" {
		return false, collections.ErrRLSMissingPrincipal
	}
	fields, err := parseDocRLSFields(doc, s.effectiveTenantField(), s.effectiveRepoField(), s.effectiveNamespaceField())
	if err != nil {
		return false, nil
	}
	if s.TenantID != "" && fields.tenantID != s.TenantID {
		return false, nil
	}
	if fields.repo != "" {
		return s.CanAccess(fields.repo, fields.namespace, ActionRead), nil
	}
	// If there is no repo field, tenant match is sufficient for admins or
	// callers with at least read role; fail closed if tenantID is empty,
	// enforce bearer token scopes, and deny repo-constrained tokens unless
	// explicitly granted wildcard access.
	if s.TenantID == "" {
		return false, collections.ErrRLSMissingPrincipal
	}
	if !s.Role.AllowsAction(ActionRead) {
		return false, nil
	}
	if s.AuthMethod == AuthMethodToken {
		if !tokenScopesAllow(s.TokenScopes, ActionRead) {
			return false, nil
		}
		if len(s.TokenRepos) > 0 && !repoInAllowlist(s.TokenRepos, "") {
			return false, nil
		}
	}
	return true, nil
}

// CanWriteDoc evaluates whether this scope may write a JSON document under RLS.
func (s RLSScope) CanWriteDoc(doc []byte) error {
	if s.AllowBypass {
		return nil
	}
	if s.SubjectID == "" {
		return collections.ErrRLSMissingPrincipal
	}
	fields, err := parseDocRLSFields(doc, s.effectiveTenantField(), s.effectiveRepoField(), s.effectiveNamespaceField())
	if err != nil {
		return fmt.Errorf("%w: malformed document", collections.ErrRLSDenied)
	}
	if s.TenantID != "" && fields.tenantID != s.TenantID {
		return fmt.Errorf("%w: tenant mismatch", collections.ErrRLSDenied)
	}
	if fields.repo != "" {
		if !s.CanAccess(fields.repo, fields.namespace, ActionWrite) {
			return fmt.Errorf("%w: write denied for repo %q", collections.ErrRLSDenied, fields.repo)
		}
		return nil
	}
	if s.TenantID == "" {
		return collections.ErrRLSMissingPrincipal
	}
	if !s.Role.AllowsAction(ActionWrite) {
		return fmt.Errorf("%w: role %q cannot write", collections.ErrRLSDenied, s.Role)
	}
	if s.AuthMethod == AuthMethodToken {
		if !tokenScopesAllow(s.TokenScopes, ActionWrite) {
			return fmt.Errorf("%w: token lacks write scope", collections.ErrRLSDenied)
		}
		if len(s.TokenRepos) > 0 && !repoInAllowlist(s.TokenRepos, "") {
			return fmt.Errorf("%w: repo-constrained token denied for document without repo", collections.ErrRLSDenied)
		}
	}
	return nil
}

// ToCollectionsPolicy returns a fail-closed treedb.dev/collections RLSPolicy
// bound to this scope's tenant/repo/namespace rules.
func (s RLSScope) ToCollectionsPolicy() collections.RLSPolicy {
	tenantField := s.effectiveTenantField()
	repoField := s.effectiveRepoField()
	namespaceField := s.effectiveNamespaceField()

	return collections.RLSPolicy{
		Enabled:     true,
		TenantField: tenantField,
		FailClosed:  true,
		ReadPredicate: func(_ context.Context, cp collections.Principal, doc []byte) (bool, error) {
			if cp.AllowBypass {
				return true, nil
			}
			if cp.SubjectID == "" {
				return false, collections.ErrRLSMissingPrincipal
			}
			if cp.SubjectID != s.SubjectID {
				return false, nil
			}
			scoped := s.WithFields(tenantField, repoField, namespaceField)
			if cp.TenantID != "" {
				scoped.TenantID = cp.TenantID
			}
			return scoped.CanReadDoc(doc)
		},
		WriteCheck: func(_ context.Context, cp collections.Principal, doc []byte) error {
			if cp.AllowBypass {
				return nil
			}
			if cp.SubjectID == "" {
				return collections.ErrRLSMissingPrincipal
			}
			if cp.SubjectID != s.SubjectID {
				return collections.ErrRLSDenied
			}
			scoped := s.WithFields(tenantField, repoField, namespaceField)
			if cp.TenantID != "" {
				scoped.TenantID = cp.TenantID
			}
			return scoped.CanWriteDoc(doc)
		},
	}
}

type docRLSFields struct {
	tenantID  string
	repo      string
	namespace string
}

func parseDocRLSFields(doc []byte, tenantField, repoField, namespaceField string) (docRLSFields, error) {
	if len(doc) == 0 {
		return docRLSFields{}, fmt.Errorf("empty document")
	}
	var f docRLSFields
	var scratch []byte
	err := jsoncodec.DecodeObjectStrict(doc, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case tenantField:
			if dt != jsonparser.String {
				return fmt.Errorf("RLS field %q must be a string", tenantField)
			}
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			f.tenantID = v
		case repoField:
			if dt != jsonparser.String {
				return fmt.Errorf("RLS field %q must be a string", repoField)
			}
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			f.repo = v
		case namespaceField:
			if dt != jsonparser.String {
				return fmt.Errorf("RLS field %q must be a string", namespaceField)
			}
			v, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			f.namespace = v
		}
		return nil
	})
	if err != nil {
		return docRLSFields{}, err
	}
	return f, nil
}
