package handler_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/labib0x9/docpine/internal/abuse"
	"github.com/labib0x9/docpine/internal/handler"
	"github.com/labib0x9/docpine/internal/model"
	"github.com/labib0x9/docpine/internal/repository"
	"github.com/labib0x9/docpine/internal/server"
	"github.com/labib0x9/docpine/internal/service"
	"github.com/labib0x9/docpine/internal/sse"
)

var secret = []byte("0123456789abcdef0123456789abcdef")

// signedToken builds a session token the way the auth service does.
func signedToken(t *testing.T, githubID int64, ttl time.Duration) string {
	t.Helper()
	payload, err := json.Marshal(model.SessionClaims{
		GithubUser: model.GithubUser{ID: githubID, Login: "dev"},
		ExpiresAt:  time.Now().Add(ttl).Unix(),
		Nonce:      fmt.Sprint(time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	return encoded + "." + sign(encoded)
}

// --- fakes -----------------------------------------------------------------

type fakeSessions struct {
	sessions map[string]*model.Session
	err      error
}

func (f *fakeSessions) GetSessionByToken(_ context.Context, token string) (*model.Session, error) {
	if f.err != nil {
		return nil, f.err
	}
	if session, ok := f.sessions[token]; ok {
		return session, nil
	}
	return nil, repository.ErrNotFound
}

type fakeAuth struct {
	mu          sync.Mutex
	callbackErr error
	lastInput   service.CallbackInput
	loggedOut   []string
	users       map[int64]*model.User
}

func (f *fakeAuth) Login(context.Context) (string, string, error) {
	return "state.sig", "https://github.example/authorize?state=state.sig", nil
}

func (f *fakeAuth) Callback(_ context.Context, input service.CallbackInput) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastInput = input
	if f.callbackErr != nil {
		return "", f.callbackErr
	}
	return "new-session-token", nil
}

func (f *fakeAuth) Logout(_ context.Context, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loggedOut = append(f.loggedOut, token)
	return nil
}

func (f *fakeAuth) Me(_ context.Context, userID int64) (*model.User, error) {
	if user, ok := f.users[userID]; ok {
		return user, nil
	}
	return nil, repository.ErrNotFound
}

type fakeLabs struct {
	listArgs   [2]int64
	listLimit  int
	createErr  error
	createRepo string
	runs       map[int64]*model.LabRun
	results    map[int64]*model.LabResult
}

func (f *fakeLabs) ListLabs(context.Context) ([]model.Lab, error) {
	return []model.Lab{{ID: 1, Name: "smoke"}}, nil
}
func (f *fakeLabs) GetLab(_ context.Context, id int64) (*model.Lab, error) {
	if id != 1 {
		return nil, repository.ErrNotFound
	}
	return &model.Lab{ID: 1, Name: "smoke"}, nil
}
func (f *fakeLabs) GetRepo(context.Context, int64) (string, error) { return "", nil }
func (f *fakeLabs) SetRepo(_ context.Context, _ int64, raw string) (string, error) {
	if raw != "acme/widget" {
		return "", service.ErrInvalidGithubRepo
	}
	return "https://github.com/acme/widget.git", nil
}
func (f *fakeLabs) CreateRun(_ context.Context, userID, labID int64, repo string) (*model.LabRun, error) {
	f.createRepo = repo
	if f.createErr != nil {
		return nil, f.createErr
	}
	return &model.LabRun{ID: 77, UserID: userID, LabID: labID, GithubRepo: repo, Status: "queued"}, nil
}
func (f *fakeLabs) GetRun(_ context.Context, userID, labID, runID int64) (*model.LabRun, error) {
	if run, ok := f.runs[runID]; ok && run.UserID == userID && run.LabID == labID {
		return run, nil
	}
	return nil, repository.ErrNotFound
}
func (f *fakeLabs) ListRuns(_ context.Context, userID, labID int64) ([]model.LabRun, error) {
	f.listArgs = [2]int64{userID, labID}
	if labID != 1 {
		return nil, repository.ErrNotFound
	}
	runs := []model.LabRun{}
	for _, run := range f.runs {
		if run.UserID == userID && run.LabID == labID {
			runs = append(runs, *run)
		}
	}
	return runs, nil
}
func (f *fakeLabs) ListUserRuns(_ context.Context, userID int64, limit int) ([]model.LabRun, error) {
	f.listLimit = limit
	runs := []model.LabRun{}
	for _, run := range f.runs {
		if run.UserID == userID {
			runs = append(runs, *run)
		}
	}
	return runs, nil
}
func (f *fakeLabs) FindRun(_ context.Context, userID, runID int64) (*model.LabRun, error) {
	if run, ok := f.runs[runID]; ok && run.UserID == userID {
		return run, nil
	}
	return nil, repository.ErrNotFound
}
func (f *fakeLabs) GetResult(_ context.Context, userID, labID, runID int64) (*model.LabResult, error) {
	if result, ok := f.results[runID]; ok && result.UserID == userID && result.LabID == labID {
		return result, nil
	}
	return nil, repository.ErrNotFound
}

// --- harness ---------------------------------------------------------------

type harness struct {
	engine   *gin.Engine
	auth     *fakeAuth
	labs     *fakeLabs
	sessions *fakeSessions
	hub      *sse.Hub
	token    string // valid session cookie for user 1
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &harness{
		auth:     &fakeAuth{users: map[int64]*model.User{1: {ID: 1, Login: "dev"}}},
		labs:     &fakeLabs{runs: map[int64]*model.LabRun{}, results: map[int64]*model.LabResult{}},
		sessions: &fakeSessions{sessions: map[string]*model.Session{}},
		hub:      sse.NewHub(),
	}
	h.token = signedToken(t, 4242, time.Hour)
	h.sessions.sessions[h.token] = &model.Session{UserID: 1, ExpiresAt: time.Now().Add(time.Hour)}
	engine, err := server.NewRouter(server.Deps{
		AuthService:    h.auth,
		LabService:     h.labs,
		Sessions:       h.sessions,
		Hub:            h.hub,
		Turnstile:      abuse.NewTurnstileValidator(""),
		SessionSecret:  secret,
		FrontendURL:    "http://frontend.test/",
		AllowedOrigins: []string{"http://frontend.test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	t.Cleanup(h.hub.Shutdown)
	return h
}

func (h *harness) do(method, target, body, cookie string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, target, reader)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("User-Agent", "handler-test")
	if cookie != "" {
		request.AddCookie(&http.Cookie{Name: "session", Value: cookie})
	}
	recorder := httptest.NewRecorder()
	h.engine.ServeHTTP(recorder, request)
	return recorder
}

func decode(t *testing.T, recorder *httptest.ResponseRecorder, into any) {
	t.Helper()
	if err := json.Unmarshal(recorder.Body.Bytes(), into); err != nil {
		t.Fatalf("decode %q: %v", recorder.Body.String(), err)
	}
}

// --- RequireAuth -----------------------------------------------------------

func TestRequireAuth(t *testing.T) {
	h := newHarness(t)
	forgedSameUser := signedToken(t, 4242, time.Hour) // valid signature, no session row

	cases := []struct {
		name   string
		cookie string
		want   int
	}{
		{"no cookie", "", http.StatusUnauthorized},
		{"garbage", "garbage", http.StatusUnauthorized},
		{"bad signature", h.token[:len(h.token)-3] + "abc", http.StatusUnauthorized},
		{"expired token", signedToken(t, 4242, -time.Minute), http.StatusUnauthorized},
		{"signed but revoked or unknown session", forgedSameUser, http.StatusUnauthorized},
		{"valid session", h.token, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := h.do(http.MethodGet, "/v1/me", "", tc.cookie).Code; got != tc.want {
				t.Fatalf("status = %d; want %d", got, tc.want)
			}
		})
	}
}

func TestRequireAuthStoreFailureIs500(t *testing.T) {
	h := newHarness(t)
	h.sessions.err = errors.New("db down")
	if got := h.do(http.MethodGet, "/v1/me", "", h.token).Code; got != http.StatusInternalServerError {
		t.Fatalf("status = %d; want 500", got)
	}
}

// --- auth handlers -----------------------------------------------------------

func TestLoginSetsStateCookieAndRedirects(t *testing.T) {
	h := newHarness(t)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		recorder := h.do(method, "/v1/auth/login", "", "")
		if recorder.Code != http.StatusFound {
			t.Fatalf("%s status = %d", method, recorder.Code)
		}
		if loc := recorder.Header().Get("Location"); !strings.HasPrefix(loc, "https://github.example/authorize") {
			t.Fatalf("location = %q", loc)
		}
		cookie := recorder.Result().Cookies()[0]
		if cookie.Name != "oauth_state" || cookie.Value != "state.sig" || !cookie.HttpOnly {
			t.Fatalf("state cookie = %+v", cookie)
		}
	}
}

func TestLoginRequiresTurnstileOnEveryVerb(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine, err := server.NewRouter(server.Deps{
		AuthService: &fakeAuth{}, LabService: &fakeLabs{}, Sessions: &fakeSessions{},
		Hub: sse.NewHub(), Turnstile: abuse.NewTurnstileValidator("real-secret"), SessionSecret: secret,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, httptest.NewRequest(method, "/v1/auth/login", nil))
		if recorder.Code != http.StatusPreconditionRequired {
			t.Fatalf("%s /login without token = %d; want 428", method, recorder.Code)
		}
	}
}

func callbackRequest(h *harness, query string, withState bool) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/v1/auth/callback"+query, nil)
	request.Header.Set("User-Agent", "browser/1.0")
	if withState {
		request.AddCookie(&http.Cookie{Name: "oauth_state", Value: "state.sig"})
	}
	recorder := httptest.NewRecorder()
	h.engine.ServeHTTP(recorder, request)
	return recorder
}

func TestCallbackSuccess(t *testing.T) {
	h := newHarness(t)
	recorder := callbackRequest(h, "?code=abc&state=state.sig", true)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	if loc := recorder.Header().Get("Location"); loc != "http://frontend.test/" {
		t.Fatalf("redirect = %q; want frontend URL", loc)
	}
	var session *http.Cookie
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == "session" {
			session = cookie
		}
	}
	if session == nil || session.Value != "new-session-token" || !session.HttpOnly {
		t.Fatalf("session cookie = %+v", session)
	}
	input := h.auth.lastInput
	if input.Code != "abc" || input.State != "state.sig" || input.StateCookie != "state.sig" || input.UserAgent != "browser/1.0" {
		t.Fatalf("callback input = %+v", input)
	}
}

func TestCallbackErrors(t *testing.T) {
	cases := []struct {
		name      string
		query     string
		withState bool
		err       error
		code      string
	}{
		{"provider denied", "?error=access_denied", true, nil, "access_denied"},
		{"provider other", "?error=redirect_uri_mismatch", true, nil, "login_failed"},
		{"missing code", "?state=state.sig", true, nil, "invalid_request"},
		{"missing state cookie", "?code=a&state=state.sig", false, nil, "invalid_state"},
		{"invalid state", "?code=a&state=state.sig", true, service.ErrInvalidAuthState, "invalid_state"},
		{"github down", "?code=a&state=state.sig", true, service.ErrFailedToCompleteGitHubLogin, "github_unavailable"},
		{"db down", "?code=a&state=state.sig", true, service.ErrFailedToCreateSession, "login_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.auth.callbackErr = tc.err
			recorder := callbackRequest(h, tc.query, tc.withState)
			if recorder.Code != http.StatusSeeOther {
				t.Fatalf("status = %d; want 303", recorder.Code)
			}
			want := "http://frontend.test/login?error=" + tc.code
			if loc := recorder.Header().Get("Location"); loc != want {
				t.Fatalf("redirect = %q; want %q", loc, want)
			}
			for _, cookie := range recorder.Result().Cookies() {
				if cookie.Name == "session" && cookie.MaxAge >= 0 {
					t.Fatalf("failed login set a session cookie")
				}
			}
		})
	}
}

func TestCallbackErrorWithoutFrontendURLIsJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	authHandler := handler.NewAuthHandler(&fakeAuth{callbackErr: service.ErrFailedToCompleteGitHubLogin}, false, "")
	engine.GET("/callback", authHandler.Callback)
	request := httptest.NewRequest(http.MethodGet, "/callback?code=a&state=state.sig", nil)
	request.AddCookie(&http.Cookie{Name: "oauth_state", Value: "state.sig"})
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), "error") {
		t.Fatalf("status = %d body = %s; want 502 JSON", recorder.Code, recorder.Body.String())
	}
}

func TestLabsArePublic(t *testing.T) {
	h := newHarness(t)
	recorder := h.do(http.MethodGet, "/v1/labs", "", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("anonymous /v1/labs = %d; want 200", recorder.Code)
	}
	var lab model.Lab
	recorder = h.do(http.MethodGet, "/v1/labs/1", "", "")
	decode(t, recorder, &lab)
	if recorder.Code != http.StatusOK || lab.Name != "smoke" {
		t.Fatalf("anonymous /v1/labs/1 = %d %+v", recorder.Code, lab)
	}
	if got := h.do(http.MethodGet, "/v1/labs/2", "", "").Code; got != http.StatusNotFound {
		t.Fatalf("unknown lab = %d; want 404", got)
	}
	if got := h.do(http.MethodGet, "/v1/labs/x", "", "").Code; got != http.StatusBadRequest {
		t.Fatalf("bad lab id = %d; want 400", got)
	}
	// Everything user-specific still requires a session.
	for _, path := range []string{"/v1/runs", "/v1/runs/1", "/v1/labs/1/runs", "/v1/me/repo"} {
		if got := h.do(http.MethodGet, path, "", "").Code; got != http.StatusUnauthorized {
			t.Fatalf("anonymous %s = %d; want 401", path, got)
		}
	}
}

func TestListUserRunsAndFindRun(t *testing.T) {
	h := newHarness(t)
	h.labs.runs[1] = &model.LabRun{ID: 1, UserID: 1, LabID: 1, Status: "passed"}
	h.labs.runs[2] = &model.LabRun{ID: 2, UserID: 1, LabID: 2, Status: "queued"}
	h.labs.runs[3] = &model.LabRun{ID: 3, UserID: 9, LabID: 1, Status: "passed"}

	recorder := h.do(http.MethodGet, "/v1/runs?limit=5", "", h.token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	var runs []model.LabRun
	decode(t, recorder, &runs)
	if len(runs) != 2 || h.labs.listLimit != 5 {
		t.Fatalf("runs = %+v limit = %d; want the caller's 2 runs, limit 5", runs, h.labs.listLimit)
	}
	h.do(http.MethodGet, "/v1/runs", "", h.token)
	if h.labs.listLimit != service.MaxRunsPage {
		t.Fatalf("default limit = %d", h.labs.listLimit)
	}
	for _, bad := range []string{"0", "101", "x"} {
		if got := h.do(http.MethodGet, "/v1/runs?limit="+bad, "", h.token).Code; got != http.StatusBadRequest {
			t.Fatalf("limit=%s status = %d; want 400", bad, got)
		}
	}

	recorder = h.do(http.MethodGet, "/v1/runs/2", "", h.token)
	var run model.LabRun
	decode(t, recorder, &run)
	if recorder.Code != http.StatusOK || run.LabID != 2 {
		t.Fatalf("find run = %d %+v", recorder.Code, run)
	}
	if got := h.do(http.MethodGet, "/v1/runs/3", "", h.token).Code; got != http.StatusNotFound {
		t.Fatalf("foreign run status = %d; want 404", got)
	}
}

func TestLogoutRevokesAndClearsCookies(t *testing.T) {
	h := newHarness(t)
	recorder := h.do(http.MethodPost, "/v1/auth/logout", "", h.token)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("status = %d", recorder.Code)
	}
	if len(h.auth.loggedOut) != 1 || h.auth.loggedOut[0] != h.token {
		t.Fatalf("logged out = %v", h.auth.loggedOut)
	}
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.MaxAge >= 0 {
			t.Fatalf("cookie %s not cleared: %+v", cookie.Name, cookie)
		}
	}
}

func TestMe(t *testing.T) {
	h := newHarness(t)
	recorder := h.do(http.MethodGet, "/v1/me", "", h.token)
	var user model.User
	decode(t, recorder, &user)
	if recorder.Code != http.StatusOK || user.ID != 1 {
		t.Fatalf("status=%d user=%+v", recorder.Code, user)
	}
}

// --- lab handlers ------------------------------------------------------------

func TestSetRepo(t *testing.T) {
	h := newHarness(t)
	if got := h.do(http.MethodPut, "/v1/me/repo", `{"github_repo":"acme/widget"}`, h.token).Code; got != http.StatusOK {
		t.Fatalf("valid repo status = %d", got)
	}
	if got := h.do(http.MethodPut, "/v1/me/repo", `{"github_repo":"bad"}`, h.token).Code; got != http.StatusBadRequest {
		t.Fatalf("invalid repo status = %d", got)
	}
	if got := h.do(http.MethodPut, "/v1/me/repo", `{not json`, h.token).Code; got != http.StatusBadRequest {
		t.Fatalf("malformed body status = %d", got)
	}
}

func TestCreateRun(t *testing.T) {
	h := newHarness(t)
	recorder := h.do(http.MethodPost, "/v1/labs/1/runs", `{"github_repo":"acme/widget"}`, h.token)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", recorder.Code, recorder.Body.String())
	}
	var run model.LabRun
	decode(t, recorder, &run)
	if run.ID != 77 || run.UserID != 1 || run.LabID != 1 || h.labs.createRepo != "acme/widget" {
		t.Fatalf("run = %+v repo=%q", run, h.labs.createRepo)
	}
}

func TestCreateRunWithoutBodyUsesSavedRepo(t *testing.T) {
	h := newHarness(t)
	if got := h.do(http.MethodPost, "/v1/labs/1/runs", "", h.token).Code; got != http.StatusAccepted {
		t.Fatalf("status = %d", got)
	}
	if h.labs.createRepo != "" {
		t.Fatalf("repo = %q; want empty so the service uses the saved repo", h.labs.createRepo)
	}
}

func TestCreateRunErrorMapping(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
		err  error
		want int
	}{
		{"bad lab id", "/v1/labs/abc/runs", `{}`, nil, http.StatusBadRequest},
		{"negative lab id", "/v1/labs/-1/runs", `{}`, nil, http.StatusBadRequest},
		{"malformed body", "/v1/labs/1/runs", `{`, nil, http.StatusBadRequest},
		{"invalid repo", "/v1/labs/1/runs", `{}`, service.ErrInvalidGithubRepo, http.StatusBadRequest},
		{"repo required", "/v1/labs/1/runs", `{}`, service.ErrRepoRequired, http.StatusBadRequest},
		{"unknown lab", "/v1/labs/9/runs", `{}`, repository.ErrNotFound, http.StatusNotFound},
		{"active run", "/v1/labs/1/runs", `{}`, service.ErrActiveRunLimit, http.StatusConflict},
		{"internal", "/v1/labs/1/runs", `{}`, errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.labs.createErr = tc.err
			recorder := h.do(http.MethodPost, tc.path, tc.body, h.token)
			if recorder.Code != tc.want {
				t.Fatalf("status = %d; want %d (%s)", recorder.Code, tc.want, recorder.Body.String())
			}
			if tc.want == http.StatusInternalServerError && strings.Contains(recorder.Body.String(), "boom") {
				t.Fatal("internal error details leaked to the client")
			}
		})
	}
}

func TestGetRunAndResultOwnership(t *testing.T) {
	h := newHarness(t)
	h.labs.runs[5] = &model.LabRun{ID: 5, UserID: 2, LabID: 1}
	h.labs.results[5] = &model.LabResult{RunID: 5, UserID: 2, LabID: 1}
	if got := h.do(http.MethodGet, "/v1/labs/1/runs/5", "", h.token).Code; got != http.StatusNotFound {
		t.Fatalf("foreign run status = %d; want 404", got)
	}
	if got := h.do(http.MethodGet, "/v1/labs/1/runs/5/result", "", h.token).Code; got != http.StatusNotFound {
		t.Fatalf("foreign result status = %d; want 404", got)
	}
}

func TestRunEndpointsAreScopedToLab(t *testing.T) {
	h := newHarness(t)
	h.labs.runs[5] = &model.LabRun{ID: 5, UserID: 1, LabID: 1, Status: "passed"}
	h.labs.results[5] = &model.LabResult{RunID: 5, UserID: 1, LabID: 1, Results: "ok"}

	for _, suffix := range []string{"", "/result", "/events"} {
		if got := h.do(http.MethodGet, "/v1/labs/1/runs/5"+suffix, "", h.token).Code; got != http.StatusOK {
			t.Fatalf("own lab %s status = %d; want 200", suffix, got)
		}
		if got := h.do(http.MethodGet, "/v1/labs/2/runs/5"+suffix, "", h.token).Code; got != http.StatusNotFound {
			t.Fatalf("wrong lab %s status = %d; want 404", suffix, got)
		}
		if got := h.do(http.MethodGet, "/v1/labs/1/runs/abc"+suffix, "", h.token).Code; got != http.StatusBadRequest {
			t.Fatalf("bad run id %s status = %d; want 400", suffix, got)
		}
		if got := h.do(http.MethodGet, "/v1/labs/x/runs/5"+suffix, "", h.token).Code; got != http.StatusBadRequest {
			t.Fatalf("bad lab id %s status = %d; want 400", suffix, got)
		}
	}
}

func TestListRuns(t *testing.T) {
	h := newHarness(t)
	h.labs.runs[5] = &model.LabRun{ID: 5, UserID: 1, LabID: 1}
	h.labs.runs[6] = &model.LabRun{ID: 6, UserID: 1, LabID: 2}

	recorder := h.do(http.MethodGet, "/v1/labs/1/runs", "", h.token)
	var runs []model.LabRun
	decode(t, recorder, &runs)
	if recorder.Code != http.StatusOK || len(runs) != 1 || runs[0].ID != 5 {
		t.Fatalf("status=%d runs=%+v", recorder.Code, runs)
	}
	if h.labs.listArgs != [2]int64{1, 1} {
		t.Fatalf("list args = %v; want user 1, lab 1", h.labs.listArgs)
	}
	if got := h.do(http.MethodGet, "/v1/labs/9/runs", "", h.token).Code; got != http.StatusNotFound {
		t.Fatalf("unknown lab status = %d; want 404", got)
	}
	if got := h.do(http.MethodGet, "/v1/labs/zero/runs", "", h.token).Code; got != http.StatusBadRequest {
		t.Fatalf("bad lab id status = %d; want 400", got)
	}
}

// --- SSE -------------------------------------------------------------------

type sseEvent struct{ name, data string }

func readEvents(t *testing.T, body io.Reader, until string) []sseEvent {
	t.Helper()
	var events []sseEvent
	var current sseEvent
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			current.name = strings.TrimPrefix(line, "event:")
		case strings.HasPrefix(line, "data:"):
			current.data = strings.TrimPrefix(line, "data:")
		case line == "":
			if current.name != "" {
				events = append(events, current)
				if current.name == until {
					return events
				}
			}
			current = sseEvent{}
		}
	}
	return events
}

func TestEventsRejectsForeignRunWithoutHubState(t *testing.T) {
	h := newHarness(t)
	h.labs.runs[5] = &model.LabRun{ID: 5, UserID: 2, LabID: 1, Status: "running"}

	if got := h.do(http.MethodGet, "/v1/labs/1/runs/5/events", "", h.token).Code; got != http.StatusNotFound {
		t.Fatalf("status = %d; want 404", got)
	}
	if got := h.do(http.MethodGet, "/v1/labs/1/runs/999/events", "", h.token).Code; got != http.StatusNotFound {
		t.Fatalf("unknown run status = %d; want 404", got)
	}
	if h.hub.History(5) != nil || h.hub.History(999) != nil {
		t.Fatal("unauthorized requests must not allocate hub streams")
	}
}

func TestEventsReplaysFinishedRunFromDatabase(t *testing.T) {
	for status, terminal := range map[string]string{"passed": "result", "failed": "failed"} {
		t.Run(status, func(t *testing.T) {
			h := newHarness(t)
			h.labs.runs[5] = &model.LabRun{ID: 5, UserID: 1, LabID: 1, Status: status}
			h.labs.results[5] = &model.LabResult{RunID: 5, UserID: 1, LabID: 1, Results: "final output"}

			recorder := h.do(http.MethodGet, "/v1/labs/1/runs/5/events", "", h.token)
			events := readEvents(t, recorder.Body, terminal)
			if len(events) != 2 || events[0].name != "status" || events[0].data != status ||
				events[1].name != terminal || events[1].data != "final output" {
				t.Fatalf("events = %+v", events)
			}
		})
	}
}

func TestEventsStreamsLiveRun(t *testing.T) {
	h := newHarness(t)
	h.labs.runs[5] = &model.LabRun{ID: 5, UserID: 1, LabID: 1, Status: "running"}
	srv := httptest.NewServer(h.engine)
	defer srv.Close()

	request, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/labs/1/runs/5/events", nil)
	request.AddCookie(&http.Cookie{Name: "session", Value: h.token})
	response, err := srv.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if ct := response.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type = %q", ct)
	}

	go func() {
		// Wait until the handler has subscribed, then publish.
		deadline := time.Now().Add(2 * time.Second)
		for h.hub.Subscribers(5) == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		h.hub.Publish(5, sse.Event{Type: "output", Data: "hello"})
		h.hub.Finish(5, sse.Event{Type: "result", Data: "hello"})
	}()

	events := readEvents(t, response.Body, "result")
	names := []string{}
	for _, event := range events {
		names = append(names, event.name)
	}
	if strings.Join(names, ",") != "status,output,result" {
		t.Fatalf("events = %v", names)
	}
}
