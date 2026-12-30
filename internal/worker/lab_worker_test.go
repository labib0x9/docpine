package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labib0x9/docpine/internal/config"
	"github.com/labib0x9/docpine/internal/model"
	"github.com/labib0x9/docpine/internal/queue"
	"github.com/labib0x9/docpine/internal/repository"
	"github.com/labib0x9/docpine/internal/runner"
)

// --- fakes -----------------------------------------------------------------

type fakeStore struct {
	mu       sync.Mutex
	runs     map[int64]*model.LabRun
	labs     map[int64]*model.Lab
	statuses []string
	result   *model.LabResult
	getErr   error
	saveErr  error
}

func (f *fakeStore) GetRun(_ context.Context, id int64) (*model.LabRun, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if run, ok := f.runs[id]; ok {
		return run, nil
	}
	return nil, repository.ErrNotFound
}

func (f *fakeStore) GetLab(_ context.Context, id int64) (*model.Lab, error) {
	if lab, ok := f.labs[id]; ok {
		return lab, nil
	}
	return nil, repository.ErrNotFound
}

func (f *fakeStore) UpdateRunStatus(_ context.Context, _ int64, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, status)
	return nil
}

func (f *fakeStore) SaveResult(_ context.Context, result model.LabResult) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.result = &result
	return nil
}

func (f *fakeStore) lastStatus() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.statuses) == 0 {
		return ""
	}
	return f.statuses[len(f.statuses)-1]
}

type fakeEvents struct {
	mu     sync.Mutex
	events []queue.LabEvent
}

func (f *fakeEvents) PublishEvent(_ context.Context, event queue.LabEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
	return nil
}

func (f *fakeEvents) types() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, event := range f.events {
		out = append(out, event.Type)
	}
	return out
}

// fakeSandbox runs commands through a script keyed by command text.
type fakeSandbox struct {
	script   map[string]func(ctx context.Context, out func(string)) (int, error)
	executed []string
	closed   bool
}

func (s *fakeSandbox) Exec(ctx context.Context, command string, out func(string)) (int, error) {
	s.executed = append(s.executed, command)
	if step, ok := s.script[command]; ok {
		return step(ctx, out)
	}
	out("ran " + command + "\n")
	return 0, nil
}

func (s *fakeSandbox) Close() error { s.closed = true; return nil }

type fakeRunner struct {
	sandbox  *fakeSandbox
	startErr error
	opts     runner.Options
	files    []string
}

func (r *fakeRunner) Start(_ context.Context, opts runner.Options) (Sandbox, error) {
	r.opts = opts
	if r.startErr != nil {
		return nil, r.startErr
	}
	_ = filepath.WalkDir(opts.CopyDir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			rel, _ := filepath.Rel(opts.CopyDir, path)
			r.files = append(r.files, rel)
		}
		return nil
	})
	return r.sandbox, nil
}

func writeFileCloner(files map[string]string) Cloner {
	return func(_ context.Context, _ string, dest string) error {
		for name, content := range files {
			path := filepath.Join(dest, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				return err
			}
		}
		return nil
	}
}

type fixture struct {
	store  *fakeStore
	events *fakeEvents
	runner *fakeRunner
	worker *Worker
}

func newFixture(t *testing.T, tests []string, cfg config.Lab, opts ...Option) *fixture {
	t.Helper()
	f := &fixture{
		store: &fakeStore{
			runs: map[int64]*model.LabRun{1: {ID: 1, UserID: 7, LabID: 3, GithubRepo: "https://github.com/acme/widget.git", Status: "queued"}},
			labs: map[int64]*model.Lab{3: {ID: 3, Tests: tests}},
		},
		events: &fakeEvents{},
		runner: &fakeRunner{sandbox: &fakeSandbox{script: map[string]func(context.Context, func(string)) (int, error){}}},
	}
	if cfg.Image == "" {
		cfg.Image = "alpine:3.20"
	}
	opts = append([]Option{WithCloner(writeFileCloner(map[string]string{"README.md": "hi", ".git/HEAD": "ref"}))}, opts...)
	f.worker = New(f.store, f.events, f.runner, &cfg, opts...)
	return f
}

// --- tests -----------------------------------------------------------------

func TestProcessPassingRun(t *testing.T) {
	f := newFixture(t, []string{"make build", "  ", "make test"}, config.Lab{CPUs: 0.5, PidsLimit: 64, MemoryLimit: 1 << 28})

	if err := f.worker.Process(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.store.statuses, ","); got != "running,passed" {
		t.Fatalf("statuses = %s", got)
	}
	sandbox := f.runner.sandbox
	if strings.Join(sandbox.executed, "|") != "make build|make test" {
		t.Fatalf("executed = %v (blank tests must be skipped, all tests share one sandbox)", sandbox.executed)
	}
	if !sandbox.closed {
		t.Fatal("sandbox was not closed")
	}
	if f.runner.opts.NetworkMode != "none" || f.runner.opts.NanoCPUs != 500_000_000 || f.runner.opts.PidsLimit != 64 {
		t.Fatalf("sandbox options = %+v", f.runner.opts)
	}
	if !strings.Contains(f.store.result.Results, "> test 1: make build") || !strings.Contains(f.store.result.Results, "ran make test") {
		t.Fatalf("result = %q", f.store.result.Results)
	}
	types := f.events.types()
	if types[0] != "status" || types[len(types)-1] != "result" {
		t.Fatalf("events = %v", types)
	}
}

func TestProcessStopsAtFirstFailingTest(t *testing.T) {
	f := newFixture(t, []string{"one", "two", "three"}, config.Lab{})
	f.runner.sandbox.script["two"] = func(_ context.Context, out func(string)) (int, error) {
		out("boom\n")
		return 2, nil
	}

	if err := f.worker.Process(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if f.store.lastStatus() != StatusFailed {
		t.Fatalf("status = %s", f.store.lastStatus())
	}
	if len(f.runner.sandbox.executed) != 2 {
		t.Fatalf("executed = %v; test three must not run", f.runner.sandbox.executed)
	}
	if !strings.Contains(f.store.result.Results, "test 2 exited with code 2") {
		t.Fatalf("result = %q", f.store.result.Results)
	}
	if types := f.events.types(); types[len(types)-1] != "failed" {
		t.Fatalf("terminal event = %v", types)
	}
}

func TestProcessCopiesClonedRepoIntoSandbox(t *testing.T) {
	f := newFixture(t, []string{"true"}, config.Lab{})
	if err := f.worker.Process(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, file := range f.runner.files {
		if file == "README.md" {
			found = true
		}
	}
	if !found {
		t.Fatalf("workspace files = %v", f.runner.files)
	}
}

func TestProcessFailsRunOnInfrastructureErrors(t *testing.T) {
	cases := map[string]func(*fixture){
		"clone fails": func(f *fixture) {
			f.worker.clone = func(context.Context, string, string) error { return errors.New("repository not found") }
		},
		"sandbox fails to start": func(f *fixture) { f.runner.startErr = errors.New("no image") },
		"exec errors": func(f *fixture) {
			f.runner.sandbox.script["true"] = func(context.Context, func(string)) (int, error) { return 0, errors.New("exec failed") }
		},
		"invalid stored repo": func(f *fixture) { f.store.runs[1].GithubRepo = "not-a-repo" },
		"lab deleted":         func(f *fixture) { delete(f.store.labs, 3) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, []string{"true"}, config.Lab{})
			mutate(f)
			if err := f.worker.Process(context.Background(), 1); err != nil {
				t.Fatalf("infrastructure failures must complete the run, not retry: %v", err)
			}
			if f.store.lastStatus() != StatusFailed || f.store.result == nil {
				t.Fatalf("status=%s result=%v", f.store.lastStatus(), f.store.result)
			}
		})
	}
}

func TestProcessRejectsOversizedRepo(t *testing.T) {
	f := newFixture(t, []string{"true"}, config.Lab{MaxRepoBytes: 10},
		WithCloner(writeFileCloner(map[string]string{"big.bin": strings.Repeat("x", 64)})))
	if err := f.worker.Process(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.store.result.Results, "larger than") || len(f.runner.sandbox.executed) != 0 {
		t.Fatalf("result = %q executed=%v", f.store.result.Results, f.runner.sandbox.executed)
	}
}

func TestProcessTimesOut(t *testing.T) {
	f := newFixture(t, []string{"sleep"}, config.Lab{Timeout: 50 * time.Millisecond})
	f.runner.sandbox.script["sleep"] = func(ctx context.Context, _ func(string)) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	if err := f.worker.Process(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if f.store.lastStatus() != StatusFailed || !strings.Contains(f.store.result.Results, "timed out after 50ms") {
		t.Fatalf("status=%s result=%q", f.store.lastStatus(), f.store.result.Results)
	}
}

func TestProcessCapsOutput(t *testing.T) {
	f := newFixture(t, []string{"spam"}, config.Lab{MaxOutputBytes: 100})
	f.runner.sandbox.script["spam"] = func(_ context.Context, out func(string)) (int, error) {
		for range 50 {
			out(strings.Repeat("y", 40))
		}
		return 0, nil
	}
	if err := f.worker.Process(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	result := f.store.result.Results
	if len(result) > 100+len(truncatedNotice) || !strings.HasSuffix(result, truncatedNotice) {
		t.Fatalf("result (%d bytes) = %q", len(result), result)
	}
	outputEvents := 0
	for _, kind := range f.events.types() {
		if kind == "output" {
			outputEvents++
		}
	}
	if outputEvents > 5 {
		t.Fatalf("output events = %d; streaming must stop at the cap", outputEvents)
	}
}

func TestProcessSanitizesStoredOutput(t *testing.T) {
	f := newFixture(t, []string{"bin"}, config.Lab{})
	f.runner.sandbox.script["bin"] = func(_ context.Context, out func(string)) (int, error) {
		out("ok\x00\xff\xfe")
		return 0, nil
	}
	if err := f.worker.Process(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(f.store.result.Results, 0) || !strings.Contains(f.store.result.Results, "ok�") {
		t.Fatalf("result = %q", f.store.result.Results)
	}
}

func TestProcessSkipsUnknownAndFinishedRuns(t *testing.T) {
	f := newFixture(t, []string{"true"}, config.Lab{})
	if err := f.worker.Process(context.Background(), 404); err != nil {
		t.Fatalf("unknown run must be dropped, got %v", err)
	}
	f.store.runs[1].Status = StatusPassed
	if err := f.worker.Process(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if len(f.store.statuses) != 0 {
		t.Fatalf("statuses = %v; nothing should change", f.store.statuses)
	}
}

func TestProcessReturnsTransientErrors(t *testing.T) {
	f := newFixture(t, []string{"true"}, config.Lab{})
	f.store.getErr = errors.New("db down")
	if err := f.worker.Process(context.Background(), 1); err == nil {
		t.Fatal("database errors must be returned for a retry")
	}

	f = newFixture(t, []string{"true"}, config.Lab{})
	f.store.saveErr = errors.New("db down")
	if err := f.worker.Process(context.Background(), 1); err == nil {
		t.Fatal("failure to persist the result must be returned for a retry")
	}
}

func TestProcessShutdownLeavesRunForRedelivery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := newFixture(t, []string{"long"}, config.Lab{})
	f.runner.sandbox.script["long"] = func(execCtx context.Context, _ func(string)) (int, error) {
		cancel()
		<-execCtx.Done()
		return 0, execCtx.Err()
	}
	err := f.worker.Process(ctx, 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v; want context.Canceled", err)
	}
	if f.store.result != nil || f.store.lastStatus() != StatusRunning {
		t.Fatalf("run must stay running without a result; status=%s", f.store.lastStatus())
	}
	if !f.runner.sandbox.closed {
		t.Fatal("sandbox must be cleaned up on shutdown")
	}
}

func TestCappedOutput(t *testing.T) {
	var forwarded []string
	output := newCappedOutput(5, func(chunk string) { forwarded = append(forwarded, chunk) })
	output.Write("abc")
	output.Write("defgh")
	output.Write("ignored")
	if output.String() != "abcde"+truncatedNotice {
		t.Fatalf("output = %q", output.String())
	}
	if len(forwarded) != 2 {
		t.Fatalf("forwarded = %v", forwarded)
	}
}
