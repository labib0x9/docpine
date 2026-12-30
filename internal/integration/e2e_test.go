//go:build integration

package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/labib0x9/docpine/internal/abuse"
	"github.com/labib0x9/docpine/internal/config"
	"github.com/labib0x9/docpine/internal/model"
	"github.com/labib0x9/docpine/internal/queue"
	"github.com/labib0x9/docpine/internal/repository"
	"github.com/labib0x9/docpine/internal/runner"
	"github.com/labib0x9/docpine/internal/server"
	"github.com/labib0x9/docpine/internal/service"
	"github.com/labib0x9/docpine/internal/sse"
	"github.com/labib0x9/docpine/internal/worker"
)

const frontendURL = "http://frontend.test/"

// stack is a fully wired API + worker.
type stack struct {
	api    *httptest.Server
	client *http.Client
	labID  int64
}

func newStack(t *testing.T, tests ...string) *stack {
	t.Helper()
	e := env(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	github := fakeGitHubServer(t)
	secret := []byte("integration-secret-0123456789abcdef")
	jobs, events := uniqueName(t, "jobs"), uniqueName(t, "events")

	// API side.
	apiQueue, err := queue.New(e.rabbitURL, jobs, events)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { apiQueue.Close() })
	authRepo := repository.NewAuthRepository(e.db)
	labRepo := repository.NewLabRepository(e.db)
	hub := sse.NewHub()
	t.Cleanup(hub.Shutdown)

	gin.SetMode(gin.TestMode)
	engine, err := server.NewRouter(server.Deps{
		AuthService: service.NewAuthService(&config.OAuthGithub{
			ClientID:           "id",
			ClientSecret:       "secret",
			CallbackURL:        "http://api.test/v1/auth/callback",
			GithubAuthorizeURL: github.URL + "/login/oauth/authorize",
			TokenURL:           github.URL + "/login/oauth/access_token",
			UserURL:            github.URL + "/user",
			SessionSecret:      secret,
		}, authRepo),
		LabService:    service.NewLabService(labRepo, apiQueue, service.LabOptions{MaxActiveRuns: 1, StaleAfter: time.Hour}),
		Sessions:      authRepo,
		Hub:           hub,
		Turnstile:     abuse.NewTurnstileValidator(""),
		SessionSecret: secret,
		FrontendURL:   frontendURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = apiQueue.ConsumeEvents(ctx, server.EventBridge(hub)) }()
	api := httptest.NewServer(engine)
	t.Cleanup(api.Close)

	// Worker side, with a real Docker sandbox and a local "clone".
	workerQueue, err := queue.New(e.rabbitURL, jobs, events)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { workerQueue.Close() })
	dockerRunner, err := runner.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dockerRunner.Close() })
	labWorker := worker.New(labRepo, workerQueue, worker.DockerRunner{Runner: dockerRunner}, &config.Lab{
		Image:       "alpine:3.20",
		Timeout:     2 * time.Minute,
		MemoryLimit: 128 << 20,
		CPUs:        1,
	}, worker.WithCloner(func(_ context.Context, repoURL, dest string) error {
		if repoURL != "https://github.com/acme/widget.git" {
			return fmt.Errorf("unexpected repo %s", repoURL)
		}
		return os.WriteFile(filepath.Join(dest, "README.md"), []byte("hello from the repo\n"), 0o644)
	}))
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		_ = workerQueue.Consume(ctx, labWorker.Process)
	}()
	// Cleanups run last-in-first-out: stop the worker (its in-flight job is
	// requeued) before the connections it uses are closed.
	t.Cleanup(func() {
		cancel()
		select {
		case <-workerDone:
		case <-time.After(30 * time.Second):
			t.Error("worker did not stop")
		}
	})

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar:     jar,
		Timeout: 3 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &stack{api: api, client: client, labID: insertLab(t, e.db, "smoke", tests...)}
}

func fakeGitHubServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"gho_integration"}`))
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gho_integration" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(model.GithubUser{ID: 9001, Login: "octocat"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func (s *stack) request(t *testing.T, method, path, body string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, s.api.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func expectStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s %s = %d; want %d: %s", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, want, body)
	}
}

// login runs the OAuth dance against the fake GitHub and returns the session token.
func (s *stack) login(t *testing.T) string {
	t.Helper()
	resp := s.request(t, http.MethodGet, "/v1/auth/login", "")
	expectStatus(t, resp, http.StatusFound)
	authorize, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := authorize.Query().Get("state")

	resp = s.request(t, http.MethodGet, "/v1/auth/callback?code=c0de&state="+url.QueryEscape(state), "")
	expectStatus(t, resp, http.StatusSeeOther)
	if loc := resp.Header.Get("Location"); loc != frontendURL {
		t.Fatalf("post-login redirect = %q; want %q", loc, frontendURL)
	}
	apiURL, _ := url.Parse(s.api.URL)
	for _, cookie := range s.client.Jar.Cookies(apiURL) {
		if cookie.Name == "session" {
			return cookie.Value
		}
	}
	t.Fatal("no session cookie after login")
	return ""
}

func (s *stack) createRun(t *testing.T, body string) model.LabRun {
	t.Helper()
	resp := s.request(t, http.MethodPost, fmt.Sprintf("/v1/labs/%d/runs", s.labID), body)
	expectStatus(t, resp, http.StatusAccepted)
	var run model.LabRun
	if err := json.NewDecoder(resp.Body).Decode(&run); err != nil {
		t.Fatal(err)
	}
	return run
}

// waitForTerminalEvent follows the SSE stream until a result/error event.
func (s *stack) waitForTerminalEvent(t *testing.T, runID int64) (string, string) {
	t.Helper()
	resp := s.request(t, http.MethodGet, fmt.Sprintf("/v1/labs/%d/runs/%d/events", s.labID, runID), "")
	expectStatus(t, resp, http.StatusOK)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
	var name string
	var data []string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimPrefix(line, "event:")
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(line, "data:"))
		case line == "":
			if name == "result" || name == "failed" {
				return name, strings.Join(data, "\n")
			}
			name, data = "", nil
		}
	}
	t.Fatalf("stream ended without a terminal event: %v", scanner.Err())
	return "", ""
}

func (s *stack) getRun(t *testing.T, runID int64) model.LabRun {
	t.Helper()
	resp := s.request(t, http.MethodGet, fmt.Sprintf("/v1/labs/%d/runs/%d", s.labID, runID), "")
	expectStatus(t, resp, http.StatusOK)
	var run model.LabRun
	if err := json.NewDecoder(resp.Body).Decode(&run); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestEndToEndPassingRun(t *testing.T) {
	s := newStack(t, "cat README.md", "echo built > artifact.txt", "test -f artifact.txt && id -u")
	token := s.login(t)

	expectStatus(t, s.request(t, http.MethodGet, "/v1/me", ""), http.StatusOK)
	expectStatus(t, s.request(t, http.MethodPut, "/v1/me/repo", `{"github_repo":"acme/widget"}`), http.StatusOK)

	// No body: the saved repo is used.
	run := s.createRun(t, "")
	if run.GithubRepo != "https://github.com/acme/widget.git" {
		t.Fatalf("run repo = %q", run.GithubRepo)
	}

	// A second run while the first is active is refused.
	expectStatus(t, s.request(t, http.MethodPost, fmt.Sprintf("/v1/labs/%d/runs", s.labID), ""), http.StatusConflict)

	event, output := s.waitForTerminalEvent(t, run.ID)
	if event != "result" {
		t.Fatalf("terminal event = %s; output:\n%s", event, output)
	}
	for _, want := range []string{"hello from the repo", "> test 3:", "65534"} {
		if !strings.Contains(output, want) {
			t.Fatalf("output missing %q:\n%s", want, output)
		}
	}

	// Runs are scoped to their lab: the same run id under another lab is 404,
	// and listing a lab only shows its own runs.
	expectStatus(t, s.request(t, http.MethodGet, fmt.Sprintf("/v1/labs/%d/runs/%d", s.labID+1000, run.ID), ""), http.StatusNotFound)
	listResp := s.request(t, http.MethodGet, fmt.Sprintf("/v1/labs/%d/runs", s.labID), "")
	expectStatus(t, listResp, http.StatusOK)
	var listed []model.LabRun
	if err := json.NewDecoder(listResp.Body).Decode(&listed); err != nil || len(listed) != 1 || listed[0].ID != run.ID {
		t.Fatalf("listed = %+v, %v", listed, err)
	}

	finished := s.getRun(t, run.ID)
	if finished.Status != "passed" || finished.StartedAt == nil || finished.FinishedAt == nil {
		t.Fatalf("run = %+v", finished)
	}
	resp := s.request(t, http.MethodGet, fmt.Sprintf("/v1/labs/%d/runs/%d/result", s.labID, run.ID), "")
	expectStatus(t, resp, http.StatusOK)
	var result model.LabResult
	_ = json.NewDecoder(resp.Body).Decode(&result)
	if !strings.Contains(result.Results, "hello from the repo") {
		t.Fatalf("persisted result = %q", result.Results)
	}

	// A late subscriber gets the outcome replayed.
	if event, _ := s.waitForTerminalEvent(t, run.ID); event != "result" {
		t.Fatalf("replayed terminal event = %s", event)
	}

	// Once finished, a new run is admitted again.
	s.createRun(t, `{"github_repo":"acme/widget"}`)

	// Logout revokes the session server-side: the old cookie stops working.
	expectStatus(t, s.request(t, http.MethodPost, "/v1/auth/logout", ""), http.StatusNoContent)
	req, _ := http.NewRequest(http.MethodGet, s.api.URL+"/v1/me", nil)
	req.AddCookie(&http.Cookie{Name: "session", Value: token})
	stale, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Body.Close()
	if stale.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked session status = %d; want 401", stale.StatusCode)
	}
}

func TestEndToEndFailingRun(t *testing.T) {
	s := newStack(t, "echo before", "exit 3", "echo never")
	s.login(t)

	run := s.createRun(t, `{"github_repo":"https://github.com/acme/widget"}`)
	event, output := s.waitForTerminalEvent(t, run.ID)
	if event != "failed" {
		t.Fatalf("terminal event = %s", event)
	}
	if !strings.Contains(output, "test 2 exited with code 3") || strings.Contains(output, "never") {
		t.Fatalf("output:\n%s", output)
	}
	if got := s.getRun(t, run.ID).Status; got != "failed" {
		t.Fatalf("status = %s", got)
	}
}

func TestEndToEndUnauthenticatedAccess(t *testing.T) {
	s := newStack(t, "true")
	for _, path := range []string{"/v1/me", "/v1/runs", "/v1/runs/1", fmt.Sprintf("/v1/labs/%d/runs", s.labID)} {
		expectStatus(t, s.request(t, http.MethodGet, path, ""), http.StatusUnauthorized)
	}
	// The lab catalogue is public.
	expectStatus(t, s.request(t, http.MethodGet, "/v1/labs", ""), http.StatusOK)
}
