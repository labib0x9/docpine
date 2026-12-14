package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labib0x9/docpine/internal/config"
	"github.com/labib0x9/docpine/internal/model"
)

// maxUserAgentLength bounds the user agent stored with a session.
const maxUserAgentLength = 512

type AuthService interface {
	Login(ctx context.Context) (string, string, error)
	Callback(ctx context.Context, input CallbackInput) (string, error)
	Logout(ctx context.Context, sessionToken string) error
	Me(ctx context.Context, userID int64) (*model.User, error)
}

// CallbackInput carries what the OAuth callback received from the browser.
type CallbackInput struct {
	StateCookie string
	Code        string
	State       string
	UserAgent   string
	SessionTTL  time.Duration
}

// AuthStore is the persistence the auth service needs.
type AuthStore interface {
	UpsertUser(ctx context.Context, user model.User) (*model.User, error)
	GetUserByID(ctx context.Context, id int64) (*model.User, error)
	CreateSession(ctx context.Context, session model.Session) error
	DeleteSession(ctx context.Context, token string) error
	DeleteExpiredSessions(ctx context.Context) (int64, error)
}

type authService struct {
	cfg    *config.OAuthGithub
	store  AuthStore
	client *http.Client
}

func NewAuthService(cfg *config.OAuthGithub, store AuthStore) AuthService {
	return &authService{cfg: cfg, store: store, client: &http.Client{Timeout: 10 * time.Second}}
}

func (a *authService) Login(ctx context.Context) (string, string, error) {
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return "", "", err
	}
	state := base64.RawURLEncoding.EncodeToString(nonce)
	state += "." + signValue(a.cfg.SessionSecret, []byte(state))

	authorize, err := url.Parse(a.cfg.GithubAuthorizeURL)
	if err != nil {
		return "", "", err
	}
	q := authorize.Query()
	q.Set("client_id", a.cfg.ClientID)
	q.Set("redirect_uri", a.cfg.CallbackURL)
	q.Set("scope", "read:user")
	q.Set("state", state)
	q.Set("allow_signup", "true")
	authorize.RawQuery = q.Encode()
	return state, authorize.String(), nil
}

func (a *authService) Callback(ctx context.Context, input CallbackInput) (string, error) {
	if !verifySignedValue(a.cfg.SessionSecret, input.State) ||
		subtle.ConstantTimeCompare([]byte(input.StateCookie), []byte(input.State)) != 1 {
		return "", ErrInvalidAuthState
	}
	token, err := a.exchangeCode(ctx, input.Code, a.cfg.CallbackURL)
	if err != nil {
		slog.Warn("github token exchange failed", "error", err)
		return "", ErrFailedToCompleteGitHubLogin
	}
	user, err := a.fetchUser(ctx, token)
	if err != nil {
		slog.Warn("github user fetch failed", "error", err)
		return "", ErrFailedToLoadGitHubProfile
	}
	session, err := newSessionToken(a.cfg.SessionSecret, input.SessionTTL, user)
	if err != nil {
		return "", ErrFailedToCreateSession
	}

	storedUser, err := a.store.UpsertUser(ctx, model.User{
		GithubID:  user.ID,
		Login:     user.Login,
		AvatarURL: user.AvatarURL,
	})
	if err != nil {
		slog.Error("failed to persist github user", "error", err)
		return "", ErrFailedToCreateSession
	}

	if err := a.store.CreateSession(ctx, model.Session{
		Token:     session,
		UserID:    storedUser.ID,
		UserAgent: truncate(input.UserAgent, maxUserAgentLength),
		ExpiresAt: time.Now().Add(input.SessionTTL),
	}); err != nil {
		slog.Error("failed to persist session", "error", err)
		return "", ErrFailedToCreateSession
	}

	// Housekeeping: logins are infrequent, so piggyback expired-session cleanup here.
	if removed, err := a.store.DeleteExpiredSessions(ctx); err != nil {
		slog.Warn("expired session cleanup failed", "error", err)
	} else if removed > 0 {
		slog.Debug("expired sessions removed", "count", removed)
	}

	return session, nil
}

func (a *authService) Logout(ctx context.Context, sessionToken string) error {
	return a.store.DeleteSession(ctx, sessionToken)
}

func (a *authService) Me(ctx context.Context, userID int64) (*model.User, error) {
	return a.store.GetUserByID(ctx, userID)
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}

func signValue(secret []byte, value []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(value)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func verifySignedValue(secret []byte, signed string) bool {
	parts := strings.Split(signed, ".")
	if len(parts) != 2 {
		return false
	}
	expected := signValue(secret, []byte(parts[0]))
	return subtle.ConstantTimeCompare([]byte(expected), []byte(parts[1])) == 1
}

func (a *authService) exchangeCode(ctx context.Context, code, redirectURI string) (string, error) {
	form := url.Values{}
	form.Set("client_id", a.cfg.ClientID)
	form.Set("client_secret", a.cfg.ClientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("token endpoint returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var result struct {
		AccessToken      string `json:"access_token"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", err
	}
	if result.Error != "" {
		return "", fmt.Errorf("%s: %s", result.Error, result.ErrorDescription)
	}
	if result.AccessToken == "" {
		return "", errors.New("empty access token")
	}
	return result.AccessToken, nil
}

func (a *authService) fetchUser(ctx context.Context, token string) (model.GithubUser, error) {
	var user model.GithubUser
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.UserURL, nil)
	if err != nil {
		return user, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "docpine-oauth")
	resp, err := a.client.Do(req)
	if err != nil {
		return user, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return user, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return user, fmt.Errorf("user endpoint returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &user); err != nil {
		return user, err
	}
	if user.ID == 0 || user.Login == "" {
		return user, errors.New("incomplete GitHub profile")
	}
	return user, nil
}

func newSessionToken(secret []byte, sessionTTL time.Duration, user model.GithubUser) (string, error) {
	// A random nonce makes every login produce a distinct token (and session
	// row), even for two logins within the same second.
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	claims := model.SessionClaims{
		GithubUser: user,
		ExpiresAt:  time.Now().Add(sessionTTL).Unix(),
		Nonce:      base64.RawURLEncoding.EncodeToString(nonce),
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	return encoded + "." + signValue(secret, []byte(encoded)), nil
}
