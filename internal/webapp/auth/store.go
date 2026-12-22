package auth

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Store defines the persistence contract for users, sessions, API tokens,
// ACL grants, and append-only audit logs. Implementations are safe for
// concurrent use and can be backed by a TreeDB collection.
type Store interface {
	// Users
	CreateUser(u User) (User, error)
	GetUser(id string) (User, error)
	GetUserByProvider(provider, providerUserID string) (User, error)
	GetUserByEmail(email string) (User, error)
	ListUsers() ([]User, error)
	UpdateUserRole(id string, role Role) (User, error)
	SetUserDisabled(id string, disabled bool) (User, error)

	// Sessions (only SHA-256 TokenHash is stored)
	CreateSession(s Session) (Session, error)
	GetSession(id string) (Session, error)
	GetSessionByTokenHash(hash string) (Session, error)
	RevokeSession(id string, now time.Time) error
	RevokeUserSessions(userID string, now time.Time) error

	// API Tokens (only SHA-256 TokenHash is stored)
	CreateAPIToken(t APIToken) (APIToken, error)
	GetAPIToken(id string) (APIToken, error)
	GetAPITokenByHash(hash string) (APIToken, error)
	ListAPITokens(userID string) ([]APIToken, error)
	RevokeAPIToken(id string, now time.Time) error
	TouchAPIToken(id string, now time.Time) error

	// ACL Grants
	CreateGrant(g ACLGrant) (ACLGrant, error)
	GetGrant(id string) (ACLGrant, error)
	ListGrantsForUser(userID string) ([]ACLGrant, error)
	ListAllGrants() ([]ACLGrant, error)
	RevokeGrant(id string) error

	// Append-only Audit Log
	AppendAudit(ev AuditEvent) error
	ListAudit(limit int) ([]AuditEvent, error)
}

// MemoryStore is a thread-safe in-memory implementation of Store suitable for
// tests, local development, and as a reference implementation for TreeDB-backed stores.
type MemoryStore struct {
	mu sync.RWMutex

	users         map[string]User
	userByEmail   map[string]string
	userByProvKey map[string]string

	sessions          map[string]Session
	sessionByTokHash  map[string]string
	apiTokens         map[string]APIToken
	apiTokenByTokHash map[string]string
	grants            map[string]ACLGrant
	audit             []AuditEvent
}

// NewMemoryStore constructs an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		users:             make(map[string]User),
		userByEmail:       make(map[string]string),
		userByProvKey:     make(map[string]string),
		sessions:          make(map[string]Session),
		sessionByTokHash:  make(map[string]string),
		apiTokens:         make(map[string]APIToken),
		apiTokenByTokHash: make(map[string]string),
		grants:            make(map[string]ACLGrant),
	}
}

func providerKey(provider, providerUserID string) string {
	return strings.ToLower(strings.TrimSpace(provider)) + "\x00" + strings.TrimSpace(providerUserID)
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func cloneStrings(src []string) []string {
	if len(src) == 0 {
		return nil
	}
	dst := make([]string, len(src))
	copy(dst, src)
	return dst
}

func cloneDetails(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneSession(s Session) Session {
	s.RevokedAt = cloneTimePtr(s.RevokedAt)
	return s
}

func cloneAPIToken(t APIToken) APIToken {
	t.Scopes = cloneStrings(t.Scopes)
	t.Repos = cloneStrings(t.Repos)
	t.ExpiresAt = cloneTimePtr(t.ExpiresAt)
	t.RevokedAt = cloneTimePtr(t.RevokedAt)
	t.LastUsedAt = cloneTimePtr(t.LastUsedAt)
	return t
}

func cloneGrant(g ACLGrant) ACLGrant {
	g.ExpiresAt = cloneTimePtr(g.ExpiresAt)
	return g
}

func cloneAudit(ev AuditEvent) AuditEvent {
	ev.Details = cloneDetails(ev.Details)
	return ev
}

// CreateUser persists a new user.
func (s *MemoryStore) CreateUser(u User) (User, error) {
	u.Email = strings.ToLower(strings.TrimSpace(u.Email))
	if u.Email == "" {
		return User{}, fmt.Errorf("%w: email is required", ErrInvalidInput)
	}
	if !u.Role.Valid() {
		return User{}, fmt.Errorf("%w: invalid role %q", ErrInvalidInput, u.Role)
	}
	if u.ID == "" {
		id, err := GenerateID("usr")
		if err != nil {
			return User{}, err
		}
		u.ID = id
	}
	now := time.Now().UTC()
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now
	}
	if u.UpdatedAt.IsZero() {
		u.UpdatedAt = u.CreatedAt
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.users[u.ID]; exists {
		return User{}, fmt.Errorf("%w: user id %q", ErrAlreadyExists, u.ID)
	}
	if _, exists := s.userByEmail[u.Email]; exists {
		return User{}, fmt.Errorf("%w: email %q", ErrAlreadyExists, u.Email)
	}
	pk := ""
	if u.Provider != "" && u.ProviderUserID != "" {
		pk = providerKey(u.Provider, u.ProviderUserID)
		if _, exists := s.userByProvKey[pk]; exists {
			return User{}, fmt.Errorf("%w: provider identity already exists", ErrAlreadyExists)
		}
	}

	s.users[u.ID] = u
	s.userByEmail[u.Email] = u.ID
	if pk != "" {
		s.userByProvKey[pk] = u.ID
	}
	return u, nil
}

// GetUser returns a user by ID.
func (s *MemoryStore) GetUser(id string) (User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	u, ok := s.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	return u, nil
}

// GetUserByProvider returns a user by external provider and provider user ID.
func (s *MemoryStore) GetUserByProvider(provider, providerUserID string) (User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	id, ok := s.userByProvKey[providerKey(provider, providerUserID)]
	if !ok {
		return User{}, ErrNotFound
	}
	u, ok := s.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	return u, nil
}

// GetUserByEmail returns a user by email address (case-insensitive).
func (s *MemoryStore) GetUserByEmail(email string) (User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	id, ok := s.userByEmail[strings.ToLower(strings.TrimSpace(email))]
	if !ok {
		return User{}, ErrNotFound
	}
	u, ok := s.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	return u, nil
}

// ListUsers returns all users sorted by creation time ascending, then ID.
func (s *MemoryStore) ListUsers() ([]User, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]User, 0, len(s.users))
	for _, u := range s.users {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// UpdateUserRole updates a user's global RBAC role.
func (s *MemoryStore) UpdateUserRole(id string, role Role) (User, error) {
	if !role.Valid() {
		return User{}, fmt.Errorf("%w: invalid role %q", ErrInvalidInput, role)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	u, ok := s.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	u.Role = role
	u.UpdatedAt = time.Now().UTC()
	s.users[id] = u
	return u, nil
}

// SetUserDisabled enables or disables a user account.
func (s *MemoryStore) SetUserDisabled(id string, disabled bool) (User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	u, ok := s.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	u.Disabled = disabled
	u.UpdatedAt = time.Now().UTC()
	s.users[id] = u
	return u, nil
}

// CreateSession stores a session record whose TokenHash is already SHA-256 hashed.
func (s *MemoryStore) CreateSession(sess Session) (Session, error) {
	if sess.UserID == "" {
		return Session{}, fmt.Errorf("%w: user_id is required", ErrInvalidInput)
	}
	if len(sess.TokenHash) != 64 {
		return Session{}, fmt.Errorf("%w: token_hash must be a SHA-256 hex digest", ErrInvalidInput)
	}
	if sess.ExpiresAt.IsZero() {
		return Session{}, fmt.Errorf("%w: expires_at is required", ErrInvalidInput)
	}
	if sess.ID == "" {
		id, err := GenerateID("ses")
		if err != nil {
			return Session{}, err
		}
		sess.ID = id
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.users[sess.UserID]; !ok {
		return Session{}, fmt.Errorf("%w: user %q", ErrNotFound, sess.UserID)
	}
	if _, exists := s.sessions[sess.ID]; exists {
		return Session{}, fmt.Errorf("%w: session id %q", ErrAlreadyExists, sess.ID)
	}
	if _, exists := s.sessionByTokHash[sess.TokenHash]; exists {
		return Session{}, fmt.Errorf("%w: session token hash", ErrAlreadyExists)
	}

	stored := cloneSession(sess)
	s.sessions[stored.ID] = stored
	s.sessionByTokHash[stored.TokenHash] = stored.ID
	return cloneSession(stored), nil
}

// GetSession returns a session by ID.
func (s *MemoryStore) GetSession(id string) (Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	sess, ok := s.sessions[id]
	if !ok {
		return Session{}, ErrNotFound
	}
	return cloneSession(sess), nil
}

// GetSessionByTokenHash looks up a session by its SHA-256 token hash.
func (s *MemoryStore) GetSessionByTokenHash(hash string) (Session, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	id, ok := s.sessionByTokHash[hash]
	if !ok {
		return Session{}, ErrNotFound
	}
	sess, ok := s.sessions[id]
	if !ok {
		return Session{}, ErrNotFound
	}
	return cloneSession(sess), nil
}

// RevokeSession marks a single session as revoked.
func (s *MemoryStore) RevokeSession(id string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.sessions[id]
	if !ok {
		return ErrNotFound
	}
	if sess.RevokedAt == nil {
		t := now.UTC()
		sess.RevokedAt = &t
		s.sessions[id] = sess
	}
	return nil
}

// RevokeUserSessions revokes all active sessions belonging to userID.
func (s *MemoryStore) RevokeUserSessions(userID string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	t := now.UTC()
	for id, sess := range s.sessions {
		if sess.UserID == userID && sess.RevokedAt == nil {
			tt := t
			sess.RevokedAt = &tt
			s.sessions[id] = sess
		}
	}
	return nil
}

// CreateAPIToken stores an API token record whose TokenHash is already SHA-256 hashed.
func (s *MemoryStore) CreateAPIToken(tok APIToken) (APIToken, error) {
	if tok.UserID == "" {
		return APIToken{}, fmt.Errorf("%w: user_id is required", ErrInvalidInput)
	}
	if strings.TrimSpace(tok.Name) == "" {
		return APIToken{}, fmt.Errorf("%w: name is required", ErrInvalidInput)
	}
	if len(tok.TokenHash) != 64 {
		return APIToken{}, fmt.Errorf("%w: token_hash must be a SHA-256 hex digest", ErrInvalidInput)
	}
	if tok.ID == "" {
		id, err := GenerateID("tok")
		if err != nil {
			return APIToken{}, err
		}
		tok.ID = id
	}
	if tok.CreatedAt.IsZero() {
		tok.CreatedAt = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.users[tok.UserID]; !ok {
		return APIToken{}, fmt.Errorf("%w: user %q", ErrNotFound, tok.UserID)
	}
	if _, exists := s.apiTokens[tok.ID]; exists {
		return APIToken{}, fmt.Errorf("%w: token id %q", ErrAlreadyExists, tok.ID)
	}
	if _, exists := s.apiTokenByTokHash[tok.TokenHash]; exists {
		return APIToken{}, fmt.Errorf("%w: token hash", ErrAlreadyExists)
	}

	stored := cloneAPIToken(tok)
	s.apiTokens[stored.ID] = stored
	s.apiTokenByTokHash[stored.TokenHash] = stored.ID
	return cloneAPIToken(stored), nil
}

// GetAPIToken returns an API token by ID.
func (s *MemoryStore) GetAPIToken(id string) (APIToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	tok, ok := s.apiTokens[id]
	if !ok {
		return APIToken{}, ErrNotFound
	}
	return cloneAPIToken(tok), nil
}

// GetAPITokenByHash looks up an API token by its SHA-256 token hash.
func (s *MemoryStore) GetAPITokenByHash(hash string) (APIToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	id, ok := s.apiTokenByTokHash[hash]
	if !ok {
		return APIToken{}, ErrNotFound
	}
	tok, ok := s.apiTokens[id]
	if !ok {
		return APIToken{}, ErrNotFound
	}
	return cloneAPIToken(tok), nil
}

// ListAPITokens lists API tokens. If userID is empty, all tokens are returned.
func (s *MemoryStore) ListAPITokens(userID string) ([]APIToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]APIToken, 0, len(s.apiTokens))
	for _, tok := range s.apiTokens {
		if userID != "" && tok.UserID != userID {
			continue
		}
		out = append(out, cloneAPIToken(tok))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// RevokeAPIToken marks an API token as revoked.
func (s *MemoryStore) RevokeAPIToken(id string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tok, ok := s.apiTokens[id]
	if !ok {
		return ErrNotFound
	}
	if tok.RevokedAt == nil {
		t := now.UTC()
		tok.RevokedAt = &t
		s.apiTokens[id] = tok
	}
	return nil
}

// TouchAPIToken updates an API token's LastUsedAt timestamp.
func (s *MemoryStore) TouchAPIToken(id string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tok, ok := s.apiTokens[id]
	if !ok {
		return ErrNotFound
	}
	t := now.UTC()
	tok.LastUsedAt = &t
	s.apiTokens[id] = tok
	return nil
}

// CreateGrant creates a new repository/namespace ACL grant for a user.
func (s *MemoryStore) CreateGrant(g ACLGrant) (ACLGrant, error) {
	if g.UserID == "" {
		return ACLGrant{}, fmt.Errorf("%w: user_id is required", ErrInvalidInput)
	}
	g.Repo = strings.TrimSpace(g.Repo)
	if g.Repo == "" {
		return ACLGrant{}, fmt.Errorf("%w: repo is required", ErrInvalidInput)
	}
	if !g.Action.Valid() {
		return ACLGrant{}, fmt.Errorf("%w: invalid action %q", ErrInvalidInput, g.Action)
	}
	if g.ID == "" {
		id, err := GenerateID("grt")
		if err != nil {
			return ACLGrant{}, err
		}
		g.ID = id
	}
	if g.CreatedAt.IsZero() {
		g.CreatedAt = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.users[g.UserID]; !ok {
		return ACLGrant{}, fmt.Errorf("%w: user %q", ErrNotFound, g.UserID)
	}
	if _, exists := s.grants[g.ID]; exists {
		return ACLGrant{}, fmt.Errorf("%w: grant id %q", ErrAlreadyExists, g.ID)
	}

	stored := cloneGrant(g)
	s.grants[stored.ID] = stored
	return cloneGrant(stored), nil
}

// GetGrant returns an ACL grant by ID.
func (s *MemoryStore) GetGrant(id string) (ACLGrant, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	g, ok := s.grants[id]
	if !ok {
		return ACLGrant{}, ErrNotFound
	}
	return cloneGrant(g), nil
}

// ListGrantsForUser returns all ACL grants for userID.
func (s *MemoryStore) ListGrantsForUser(userID string) ([]ACLGrant, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []ACLGrant
	for _, g := range s.grants {
		if g.UserID == userID {
			out = append(out, cloneGrant(g))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// ListAllGrants returns all ACL grants in the store.
func (s *MemoryStore) ListAllGrants() ([]ACLGrant, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]ACLGrant, 0, len(s.grants))
	for _, g := range s.grants {
		out = append(out, cloneGrant(g))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// RevokeGrant removes an ACL grant by ID.
func (s *MemoryStore) RevokeGrant(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.grants[id]; !ok {
		return ErrNotFound
	}
	delete(s.grants, id)
	return nil
}

// AppendAudit appends an event to the append-only audit log.
func (s *MemoryStore) AppendAudit(ev AuditEvent) error {
	if strings.TrimSpace(ev.Action) == "" {
		return fmt.Errorf("%w: audit action is required", ErrInvalidInput)
	}
	if ev.ID == "" {
		id, err := GenerateID("aud")
		if err != nil {
			return err
		}
		ev.ID = id
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.audit = append(s.audit, cloneAudit(ev))
	return nil
}

// ListAudit returns audit events newest-first. If limit > 0, at most limit
// events are returned.
func (s *MemoryStore) ListAudit(limit int) ([]AuditEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n := len(s.audit)
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]AuditEvent, 0, n)
	for i := len(s.audit) - 1; i >= len(s.audit)-n; i-- {
		out = append(out, cloneAudit(s.audit[i]))
	}
	return out, nil
}
