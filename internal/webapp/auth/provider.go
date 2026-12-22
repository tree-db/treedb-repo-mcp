package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// LoginIdentity represents the verified external identity returned by a LoginProvider.
type LoginIdentity struct {
	Provider       string
	ProviderUserID string
	Email          string
	DisplayName    string
}

// LoginProvider abstracts interactive login flows (OAuth2/OIDC or explicit local dev).
type LoginProvider interface {
	Name() string
	BeginLogin(state string) (authURL string, err error)
	CompleteLogin(ctx context.Context, code, state, expectedState string) (LoginIdentity, error)
}

// GitHubOAuthConfig configures GitHubOAuthProvider.
type GitHubOAuthConfig struct {
	ClientID         string
	ClientSecret     string
	RedirectURL      string
	AuthURL          string
	TokenURL         string
	UserAPIURL       string
	UserEmailsAPIURL string
	Scopes           []string
	HTTPClient       *http.Client
}

// GitHubOAuthProvider implements LoginProvider for GitHub OAuth 2.0.
type GitHubOAuthProvider struct {
	cfg    GitHubOAuthConfig
	client *http.Client
}

const (
	defaultGitHubAuthURL       = "https://github.com/login/oauth/authorize"
	defaultGitHubTokenURL      = "https://github.com/login/oauth/access_token"
	defaultGitHubUserAPIURL    = "https://api.github.com/user"
	defaultGitHubEmailsAPIURL  = "https://api.github.com/user/emails"
	defaultGitHubHTTPTimeout   = 10 * time.Second
	maxOAuthResponseBodyBytes  = 1 << 20 // 1 MiB
)

// NewGitHubOAuthProvider validates cfg and returns a configured GitHubOAuthProvider.
func NewGitHubOAuthProvider(cfg GitHubOAuthConfig) (*GitHubOAuthProvider, error) {
	if strings.TrimSpace(cfg.ClientID) == "" {
		return nil, fmt.Errorf("%w: github client_id is required", ErrInvalidInput)
	}
	if strings.TrimSpace(cfg.ClientSecret) == "" {
		return nil, fmt.Errorf("%w: github client_secret is required", ErrInvalidInput)
	}
	if strings.TrimSpace(cfg.RedirectURL) == "" {
		return nil, fmt.Errorf("%w: github redirect_url is required", ErrInvalidInput)
	}
	if cfg.AuthURL == "" {
		cfg.AuthURL = defaultGitHubAuthURL
	}
	if cfg.TokenURL == "" {
		cfg.TokenURL = defaultGitHubTokenURL
	}
	if cfg.UserAPIURL == "" {
		cfg.UserAPIURL = defaultGitHubUserAPIURL
	}
	if cfg.UserEmailsAPIURL == "" {
		cfg.UserEmailsAPIURL = defaultGitHubEmailsAPIURL
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{"read:user", "user:email"}
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultGitHubHTTPTimeout}
	}
	return &GitHubOAuthProvider{cfg: cfg, client: client}, nil
}

// Name returns "github".
func (p *GitHubOAuthProvider) Name() string { return "github" }

// BeginLogin constructs the GitHub OAuth authorization URL with the given state token.
func (p *GitHubOAuthProvider) BeginLogin(state string) (string, error) {
	if strings.TrimSpace(state) == "" {
		return "", fmt.Errorf("%w: oauth state is required", ErrInvalidInput)
	}
	u, err := url.Parse(p.cfg.AuthURL)
	if err != nil {
		return "", fmt.Errorf("auth: invalid github auth url: %w", err)
	}
	q := u.Query()
	q.Set("client_id", p.cfg.ClientID)
	q.Set("redirect_uri", p.cfg.RedirectURL)
	q.Set("scope", strings.Join(p.cfg.Scopes, " "))
	q.Set("state", state)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// CompleteLogin verifies state, exchanges code for an access token, and fetches the GitHub user identity.
func (p *GitHubOAuthProvider) CompleteLogin(ctx context.Context, code, state, expectedState string) (LoginIdentity, error) {
	if expectedState == "" || state == "" || !ConstantTimeEqualHash(state, expectedState) {
		return LoginIdentity{}, fmt.Errorf("%w: oauth state mismatch", ErrCSRFInvalid)
	}
	if strings.TrimSpace(code) == "" {
		return LoginIdentity{}, fmt.Errorf("%w: oauth code is required", ErrInvalidInput)
	}

	accessToken, err := p.exchangeCode(ctx, code)
	if err != nil {
		return LoginIdentity{}, err
	}

	user, err := p.fetchUser(ctx, accessToken)
	if err != nil {
		return LoginIdentity{}, err
	}
	email := strings.TrimSpace(user.Email)
	if email == "" {
		email, err = p.fetchPrimaryVerifiedEmail(ctx, accessToken)
		if err != nil {
			return LoginIdentity{}, err
		}
	}
	if email == "" {
		return LoginIdentity{}, fmt.Errorf("%w: github account has no verified email", ErrUnauthorized)
	}
	displayName := strings.TrimSpace(user.Name)
	if displayName == "" {
		displayName = user.Login
	}
	return LoginIdentity{
		Provider:       "github",
		ProviderUserID: strconv.FormatInt(user.ID, 10),
		Email:          strings.ToLower(email),
		DisplayName:    displayName,
	}, nil
}

func (p *GitHubOAuthProvider) exchangeCode(ctx context.Context, code string) (string, error) {
	form := url.Values{}
	form.Set("client_id", p.cfg.ClientID)
	form.Set("client_secret", p.cfg.ClientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", p.cfg.RedirectURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("auth: github token exchange failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseBodyBytes))
	if err != nil {
		return "", fmt.Errorf("auth: reading github token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: github token endpoint returned status %d", ErrUnauthorized, resp.StatusCode)
	}

	var parsed struct {
		AccessToken string
		Error       string
		ErrorDesc   string
	}
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "access_token":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			parsed.AccessToken = s
		case "error":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			parsed.Error = s
		case "error_description":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			parsed.ErrorDesc = s
		}
		return nil
	}); err != nil {
		return "", fmt.Errorf("auth: decoding github token response: %w", err)
	}
	if parsed.Error != "" {
		return "", fmt.Errorf("%w: github oauth error %s", ErrUnauthorized, parsed.Error)
	}
	if parsed.AccessToken == "" {
		return "", fmt.Errorf("%w: empty github access token", ErrUnauthorized)
	}
	return parsed.AccessToken, nil
}

type githubUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (p *GitHubOAuthProvider) fetchUser(ctx context.Context, accessToken string) (githubUser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.UserAPIURL, nil)
	if err != nil {
		return githubUser{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := p.client.Do(req)
	if err != nil {
		return githubUser{}, fmt.Errorf("auth: github user fetch failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseBodyBytes))
	if err != nil {
		return githubUser{}, fmt.Errorf("auth: reading github user response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return githubUser{}, fmt.Errorf("%w: github user endpoint returned status %d", ErrUnauthorized, resp.StatusCode)
	}

	var u githubUser
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, value []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "id":
			n, err := jsoncodec.Int64(value, dt)
			if err != nil {
				return err
			}
			u.ID = n
		case "login":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			u.Login = s
		case "name":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			u.Name = s
		case "email":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			u.Email = s
		}
		return nil
	}); err != nil {
		return githubUser{}, fmt.Errorf("auth: decoding github user response: %w", err)
	}
	if u.ID == 0 {
		return githubUser{}, fmt.Errorf("%w: github user missing id", ErrUnauthorized)
	}
	return u, nil
}

func (p *GitHubOAuthProvider) fetchPrimaryVerifiedEmail(ctx context.Context, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.UserEmailsAPIURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := p.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("auth: github emails fetch failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseBodyBytes))
	if err != nil {
		return "", fmt.Errorf("auth: reading github emails response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: github emails endpoint returned status %d", ErrUnauthorized, resp.StatusCode)
	}

	type githubEmail struct {
		Email    string
		Primary  bool
		Verified bool
	}
	if !jsoncodec.Valid(body) {
		return "", fmt.Errorf("auth: decoding github emails response: %w", jsoncodec.ErrInvalidJSON)
	}
	var emails []githubEmail
	var scratch []byte
	if err := jsoncodec.DecodeArray(body, func(elem []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return fmt.Errorf("expected object element, got %s", dt)
		}
		var e githubEmail
		if err := jsoncodec.DecodeObject(elem, func(key, value []byte, vdt jsonparser.ValueType) error {
			switch string(key) {
			case "email":
				s, err := jsoncodec.String(value, vdt, &scratch)
				if err != nil {
					return err
				}
				e.Email = s
			case "primary":
				b, err := jsoncodec.Bool(value, vdt)
				if err != nil {
					return err
				}
				e.Primary = b
			case "verified":
				b, err := jsoncodec.Bool(value, vdt)
				if err != nil {
					return err
				}
				e.Verified = b
			}
			return nil
		}); err != nil {
			return err
		}
		emails = append(emails, e)
		return nil
	}); err != nil {
		return "", fmt.Errorf("auth: decoding github emails response: %w", err)
	}
	for _, e := range emails {
		if e.Primary && e.Verified && strings.TrimSpace(e.Email) != "" {
			return strings.TrimSpace(e.Email), nil
		}
	}
	for _, e := range emails {
		if e.Verified && strings.TrimSpace(e.Email) != "" {
			return strings.TrimSpace(e.Email), nil
		}
	}
	return "", nil
}

// LocalDevConfig configures LocalDevProvider.
// Enabled MUST be explicitly set to true; zero-value configs are rejected.
type LocalDevConfig struct {
	Enabled            bool
	DefaultUserID      string
	DefaultEmail       string
	DefaultDisplayName string
	CallbackPath       string
}

// LocalDevProvider is a strictly opt-in, loopback-only login provider for local
// development and testing. It must never be enabled in production.
type LocalDevProvider struct {
	cfg LocalDevConfig
}

// NewLocalDevProvider returns a LocalDevProvider only when cfg.Enabled is explicitly true.
func NewLocalDevProvider(cfg LocalDevConfig) (*LocalDevProvider, error) {
	if !cfg.Enabled {
		return nil, errors.New("auth: local dev login provider is disabled unless explicitly enabled")
	}
	if strings.TrimSpace(cfg.DefaultEmail) == "" {
		cfg.DefaultEmail = "dev@localhost"
	}
	if strings.TrimSpace(cfg.DefaultUserID) == "" {
		cfg.DefaultUserID = "local-dev"
	}
	if strings.TrimSpace(cfg.DefaultDisplayName) == "" {
		cfg.DefaultDisplayName = "Local Dev User"
	}
	if strings.TrimSpace(cfg.CallbackPath) == "" {
		cfg.CallbackPath = "/auth/callback"
	}
	return &LocalDevProvider{cfg: cfg}, nil
}

// Name returns "local-dev".
func (p *LocalDevProvider) Name() string { return "local-dev" }

// BeginLogin returns a local callback URL carrying the state parameter.
func (p *LocalDevProvider) BeginLogin(state string) (string, error) {
	if !p.cfg.Enabled {
		return "", ErrForbidden
	}
	if strings.TrimSpace(state) == "" {
		return "", fmt.Errorf("%w: oauth state is required", ErrInvalidInput)
	}
	q := url.Values{}
	q.Set("code", "local-dev")
	q.Set("state", state)
	return p.cfg.CallbackPath + "?" + q.Encode(), nil
}

// CompleteLogin verifies state and returns the configured local dev identity.
// HTTP handlers using LocalDevProvider should prefer CompleteLoginForRequest so
// non-loopback RemoteAddr requests are rejected.
func (p *LocalDevProvider) CompleteLogin(_ context.Context, _ string, state, expectedState string) (LoginIdentity, error) {
	if !p.cfg.Enabled {
		return LoginIdentity{}, ErrForbidden
	}
	if expectedState == "" || state == "" || !ConstantTimeEqualHash(state, expectedState) {
		return LoginIdentity{}, fmt.Errorf("%w: oauth state mismatch", ErrCSRFInvalid)
	}
	return LoginIdentity{
		Provider:       "local-dev",
		ProviderUserID: p.cfg.DefaultUserID,
		Email:          strings.ToLower(p.cfg.DefaultEmail),
		DisplayName:    p.cfg.DefaultDisplayName,
	}, nil
}

// CompleteLoginForRequest enforces that r.RemoteAddr is a loopback address
// (ignoring X-Forwarded-For or other proxy headers) before completing local dev login.
func (p *LocalDevProvider) CompleteLoginForRequest(r *http.Request, state, expectedState string) (LoginIdentity, error) {
	if r == nil || !IsLoopbackRemoteAddr(r.RemoteAddr) {
		return LoginIdentity{}, fmt.Errorf("%w: local dev login is restricted to loopback addresses", ErrForbidden)
	}
	return p.CompleteLogin(r.Context(), "local-dev", state, expectedState)
}

// IsLoopbackRemoteAddr reports whether remoteAddr represents a loopback IP or "localhost".
// It only inspects the direct socket address and never trusts forwarding headers.
func IsLoopbackRemoteAddr(remoteAddr string) bool {
	addr := strings.TrimSpace(remoteAddr)
	if addr == "" {
		return false
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
