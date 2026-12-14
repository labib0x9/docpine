package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labib0x9/docpine/internal/config"
	"github.com/labib0x9/docpine/internal/model"
	"github.com/labib0x9/docpine/internal/repository"
)

var testSecret = []byte("0123456789abcdef0123456789abcdef")

type fakeAuthStore struct {
	mu             sync.Mutex
	users          map[int64]*model.User // by github id
	sessions       []model.Session
	deleted        []string
	upsertErr      error
	sessionErr     error
	expiredCleaned int
}

func newFakeAuthStore() *fakeAuthStore {
	return &fakeAuthStore{users: map[int64]*model.User{}}
}

func (f *fakeAuthStore) UpsertUser(_ context.Context, user model.User) (*model.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.upsertErr != nil {
		return nil, f.upsertErr
	}
	if existing, ok := f.users[user.GithubID]; ok {
		existing.Login, existing.AvatarURL = user.Login, user.AvatarURL
		return existing, nil
	}
	user.ID = int64(len(f.users) + 1)
	f.users[user.GithubID] = &user
	return &user, nil
}

func (f *fakeAuthStore) GetUserByID(_ context.Context, id int64) (*model.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, user := range f.users {
		if user.ID == id {
			return user, nil
		}
	}
	return nil, repository.ErrNotFound
}

func (f *fakeAuthStore) CreateSession(_ context.Context, session model.Session) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessionErr != nil {
		return f.sessionErr
	}
	f.sessions = append(f.sessions, session)
	return nil
}

func (f *fakeAuthStore) DeleteSession(_ context.Context, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, token)
	return nil
}

func (f *fakeAuthStore) DeleteExpiredSessions(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expiredCleaned++
	return 0, nil
}

// fakeGitHub serves the OAuth token and user endpoints.
type fakeGitHub struct {
	server      *httptest.Server
	tokenStatus int
	tokenBody   string
	user        model.GithubUser
	gotCode     string
	gotAuth     string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	gh := &fakeGitHub{
		tokenStatus: http.StatusOK,
		tokenBody:   `{"access_token":"gho_test"}`,
		user:        model.GithubUser{ID: 4242, Login: "octocat", AvatarURL: "https://avatars.example/octocat"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gh.gotCode = r.PostForm.Get("code")
		w.WriteHeader(gh.tokenStatus)
		_, _ = w.Write([]byte(gh.tokenBody))
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		gh.gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(gh.user)
	})
	gh.server = httptest.NewServer(mux)
	t.Cleanup(gh.server.Close)
	return gh
}

func newTestAuthService(gh *fakeGitHub, store AuthStore) AuthService {
	return NewAuthService(&config.OAuthGithub{
		ClientID:           "client-id",
		ClientSecret:       "client-secret",
		CallbackURL:        "http://api.test/v1/auth/callback",
		GithubAuthorizeURL: gh.server.URL + "/login/oauth/authorize",
		TokenURL:           gh.server.URL + "/login/oauth/access_token",
		UserURL:            gh.server.URL + "/user",
		SessionSecret:      testSecret,
	}, store)
}

func TestLoginBuildsSignedStateAndAuthorizeURL(t *testing.T) {
	gh := newFakeGitHub(t)
	srv := newTestAuthService(gh, newFakeAuthStore())

	state, authorizeURL, err := srv.Login(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !verifySignedValue(testSecret, state) {
		t.Fatalf("state %q is not signed", state)
	}
	parsed, err := url.Parse(authorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if query.Get("state") != state || query.Get("client_id") != "client-id" || query.Get("scope") != "read:user" {
		t.Fatalf("unexpected authorize query: %v", query)
	}
	if query.Get("redirect_uri") != "http://api.test/v1/auth/callback" {
		t.Fatalf("redirect_uri = %q", query.Get("redirect_uri"))
	}
}

func TestCallbackCreatesUserAndSession(t *testing.T) {
	gh := newFakeGitHub(t)
	store := newFakeAuthStore()
	srv := newTestAuthService(gh, store)
	state, _, _ := srv.Login(context.Background())

	token, err := srv.Callback(context.Background(), CallbackInput{
		StateCookie: state, State: state, Code: "the-code",
		UserAgent: "Mozilla/5.0 " + strings.Repeat("x", 1000), SessionTTL: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gh.gotCode != "the-code" || gh.gotAuth != "Bearer gho_test" {
		t.Fatalf("github saw code=%q auth=%q", gh.gotCode, gh.gotAuth)
	}
	claims, err := ParseSessionToken(testSecret, token)
	if err != nil {
		t.Fatalf("issued token does not parse: %v", err)
	}
	if claims.ID != 4242 || claims.Login != "octocat" {
		t.Fatalf("claims = %+v", claims)
	}
	if len(store.sessions) != 1 {
		t.Fatalf("sessions = %d; want 1", len(store.sessions))
	}
	session := store.sessions[0]
	if session.Token != token || session.UserID != store.users[4242].ID {
		t.Fatalf("session = %+v", session)
	}
	if len(session.UserAgent) != maxUserAgentLength {
		t.Fatalf("user agent length = %d; want truncated to %d", len(session.UserAgent), maxUserAgentLength)
	}
	if store.expiredCleaned != 1 {
		t.Fatal("expired sessions were not cleaned up")
	}
}

func TestCallbackIssuesDistinctTokensPerLogin(t *testing.T) {
	gh := newFakeGitHub(t)
	srv := newTestAuthService(gh, newFakeAuthStore())
	state, _, _ := srv.Login(context.Background())
	input := CallbackInput{StateCookie: state, State: state, Code: "c", SessionTTL: time.Hour}

	first, err := srv.Callback(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	second, err := srv.Callback(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("two logins produced the same session token")
	}
}

func TestCallbackRejectsBadState(t *testing.T) {
	gh := newFakeGitHub(t)
	srv := newTestAuthService(gh, newFakeAuthStore())
	state, _, _ := srv.Login(context.Background())
	other, _, _ := srv.Login(context.Background())

	cases := map[string]CallbackInput{
		"cookie mismatch": {StateCookie: other, State: state, Code: "c"},
		"unsigned state":  {StateCookie: "abc.def", State: "abc.def", Code: "c"},
		"empty cookie":    {StateCookie: "", State: state, Code: "c"},
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			input.SessionTTL = time.Hour
			if _, err := srv.Callback(context.Background(), input); !errors.Is(err, ErrInvalidAuthState) {
				t.Fatalf("err = %v; want ErrInvalidAuthState", err)
			}
		})
	}
	if gh.gotCode != "" {
		t.Fatal("token endpoint must not be called for an invalid state")
	}
}

func TestCallbackGitHubFailures(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(*fakeGitHub)
		expect error
	}{
		{"token endpoint 500", func(g *fakeGitHub) { g.tokenStatus = http.StatusInternalServerError }, ErrFailedToCompleteGitHubLogin},
		{"token error payload", func(g *fakeGitHub) { g.tokenBody = `{"error":"bad_verification_code"}` }, ErrFailedToCompleteGitHubLogin},
		{"empty token", func(g *fakeGitHub) { g.tokenBody = `{}` }, ErrFailedToCompleteGitHubLogin},
		{"incomplete profile", func(g *fakeGitHub) { g.user = model.GithubUser{} }, ErrFailedToLoadGitHubProfile},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gh := newFakeGitHub(t)
			tc.setup(gh)
			store := newFakeAuthStore()
			srv := newTestAuthService(gh, store)
			state, _, _ := srv.Login(context.Background())
			_, err := srv.Callback(context.Background(), CallbackInput{StateCookie: state, State: state, Code: "c", SessionTTL: time.Hour})
			if !errors.Is(err, tc.expect) {
				t.Fatalf("err = %v; want %v", err, tc.expect)
			}
			if len(store.sessions) != 0 {
				t.Fatal("no session may be created on failure")
			}
		})
	}
}

func TestCallbackStoreFailures(t *testing.T) {
	for name, mutate := range map[string]func(*fakeAuthStore){
		"upsert user":    func(s *fakeAuthStore) { s.upsertErr = errors.New("db down") },
		"create session": func(s *fakeAuthStore) { s.sessionErr = errors.New("db down") },
	} {
		t.Run(name, func(t *testing.T) {
			gh := newFakeGitHub(t)
			store := newFakeAuthStore()
			mutate(store)
			srv := newTestAuthService(gh, store)
			state, _, _ := srv.Login(context.Background())
			_, err := srv.Callback(context.Background(), CallbackInput{StateCookie: state, State: state, Code: "c", SessionTTL: time.Hour})
			if !errors.Is(err, ErrFailedToCreateSession) {
				t.Fatalf("err = %v; want ErrFailedToCreateSession", err)
			}
		})
	}
}

func TestLogoutDeletesSession(t *testing.T) {
	store := newFakeAuthStore()
	srv := newTestAuthService(newFakeGitHub(t), store)
	if err := srv.Logout(context.Background(), "tok"); err != nil {
		t.Fatal(err)
	}
	if len(store.deleted) != 1 || store.deleted[0] != "tok" {
		t.Fatalf("deleted = %v", store.deleted)
	}
}

func TestParseSessionToken(t *testing.T) {
	user := model.GithubUser{ID: 7, Login: "dev"}
	valid, err := newSessionToken(testSecret, time.Hour, user)
	if err != nil {
		t.Fatal(err)
	}
	expired, _ := newSessionToken(testSecret, -time.Minute, user)
	otherSecret, _ := newSessionToken([]byte("ffffffffffffffffffffffffffffffff"), time.Hour, user)
	anonymous, _ := newSessionToken(testSecret, time.Hour, model.GithubUser{})

	if claims, err := ParseSessionToken(testSecret, valid); err != nil || claims.ID != 7 {
		t.Fatalf("valid token: claims=%+v err=%v", claims, err)
	}
	cases := map[string]struct {
		token string
		want  error
	}{
		"expired":        {expired, ErrExpiredSession},
		"wrong secret":   {otherSecret, ErrInvalidSession},
		"tampered":       {valid[:len(valid)-2] + "xx", ErrInvalidSession},
		"garbage":        {"not-a-token", ErrInvalidSession},
		"missing claims": {anonymous, ErrInvalidSession},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseSessionToken(testSecret, tc.token); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v; want %v", err, tc.want)
			}
		})
	}
}
