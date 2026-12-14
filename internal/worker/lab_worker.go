package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/labib0x9/docpine/internal/config"
	"github.com/labib0x9/docpine/internal/model"
	"github.com/labib0x9/docpine/internal/queue"
	"github.com/labib0x9/docpine/internal/repository"
	"github.com/labib0x9/docpine/internal/runner"
	"github.com/labib0x9/docpine/internal/utils"
)

const (
	StatusRunning = "running"
	StatusPassed  = "passed"
	StatusFailed  = "failed"

	defaultTimeout        = 10 * time.Minute
	defaultMaxOutputBytes = 1 << 20
	defaultMaxRepoBytes   = 200 << 20
	truncatedNotice       = "\n[output truncated: limit reached]\n"
)

// Sandbox runs commands for one lab run.
type Sandbox interface {
	Exec(ctx context.Context, command string, onOutput func(string)) (int, error)
	Close() error
}

// Runner starts sandboxes.
type Runner interface {
	Start(ctx context.Context, opts runner.Options) (Sandbox, error)
}

// DockerRunner adapts *runner.Runner to the Runner interface.
type DockerRunner struct{ *runner.Runner }

func (d DockerRunner) Start(ctx context.Context, opts runner.Options) (Sandbox, error) {
	sandbox, err := d.Runner.Start(ctx, opts)
	if err != nil {
		return nil, err
	}
	return sandbox, nil
}

// Cloner fetches repoURL into dest.
type Cloner func(ctx context.Context, repoURL, dest string) error

type EventPublisher interface {
	PublishEvent(ctx context.Context, event queue.LabEvent) error
}

// Store is the persistence the worker needs.
type Store interface {
	GetRun(ctx context.Context, id int64) (*model.LabRun, error)
	GetLab(ctx context.Context, id int64) (*model.Lab, error)
	UpdateRunStatus(ctx context.Context, id int64, status string) error
	SaveResult(ctx context.Context, result model.LabResult) error
}

type Worker struct {
	repo           Store
	events         EventPublisher
	runner         Runner
	clone          Cloner
	image          string
	timeout        time.Duration
	memory         int64
	nanoCPUs       int64
	pidsLimit      int64
	maxOutputBytes int
	maxRepoBytes   int64
}

// Option customises a Worker.
type Option func(*Worker)

// WithCloner replaces git clone (used by tests).
func WithCloner(clone Cloner) Option { return func(w *Worker) { w.clone = clone } }

func New(repo Store, events EventPublisher, sandboxRunner Runner, cfg *config.Lab, opts ...Option) *Worker {
	w := &Worker{
		repo:           repo,
		events:         events,
		runner:         sandboxRunner,
		clone:          GitClone,
		image:          cfg.Image,
		timeout:        cfg.Timeout,
		memory:         cfg.MemoryLimit,
		nanoCPUs:       int64(cfg.CPUs * 1e9),
		pidsLimit:      cfg.PidsLimit,
		maxOutputBytes: cfg.MaxOutputBytes,
		maxRepoBytes:   cfg.MaxRepoBytes,
	}
	if w.timeout <= 0 {
		w.timeout = defaultTimeout
	}
	if w.maxOutputBytes <= 0 {
		w.maxOutputBytes = defaultMaxOutputBytes
	}
	if w.maxRepoBytes <= 0 {
		w.maxRepoBytes = defaultMaxRepoBytes
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

// Process executes one run. Its return value drives the queue's ack policy:
//   - nil: done (including runs that failed, or that no longer exist).
//   - ctx.Err(): the worker is shutting down; the job is requeued and the
//     run, still "running", is picked up again.
//   - other errors: transient infrastructure failures worth one retry.
func (w *Worker) Process(ctx context.Context, runID int64) error {
	run, err := w.repo.GetRun(ctx, runID)
	if errors.Is(err, repository.ErrNotFound) {
		slog.Warn("dropping job for unknown run", "run_id", runID)
		return nil
	}
	if err != nil {
		return err
	}
	if run.Status == StatusPassed || run.Status == StatusFailed {
		return nil
	}
	lab, err := w.repo.GetLab(ctx, run.LabID)
	if errors.Is(err, repository.ErrNotFound) {
		return w.complete(ctx, run, StatusFailed, "lab no longer exists\n")
	}
	if err != nil {
		return err
	}
	if err := w.repo.UpdateRunStatus(ctx, run.ID, StatusRunning); err != nil {
		return err
	}
	w.emit(ctx, run.ID, "status", StatusRunning)

	output := newCappedOutput(w.maxOutputBytes, func(chunk string) { w.emit(ctx, run.ID, "output", chunk) })
	status := w.execute(ctx, run, lab, output)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return w.complete(ctx, run, status, output.String())
}

// execute clones and runs every test, writing progress to output, and
// returns the final status. Infrastructure problems are reported in the
// output and fail the run rather than being retried.
func (w *Worker) execute(ctx context.Context, run *model.LabRun, lab *model.Lab, output *cappedOutput) string {
	runCtx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()

	dir, err := os.MkdirTemp("", "docpine-lab-*")
	if err != nil {
		output.Write(fmt.Sprintf("could not prepare workspace: %v\n", err))
		return StatusFailed
	}
	defer os.RemoveAll(dir)

	repoURL, ok := utils.NormalizeGithubRepo(run.GithubRepo)
	if !ok {
		output.Write(fmt.Sprintf("invalid github repo %q\n", run.GithubRepo))
		return StatusFailed
	}
	if err := w.clone(runCtx, repoURL, dir); err != nil {
		output.Write(fmt.Sprintf("clone failed: %v\n", w.describe(runCtx, err)))
		return StatusFailed
	}
	size, err := dirSize(dir, w.maxRepoBytes)
	if err != nil {
		output.Write(fmt.Sprintf("could not inspect repository: %v\n", err))
		return StatusFailed
	}
	if size > w.maxRepoBytes {
		output.Write(fmt.Sprintf("repository is larger than the %d MiB limit\n", w.maxRepoBytes>>20))
		return StatusFailed
	}

	sandbox, err := w.runner.Start(runCtx, runner.Options{
		Image:       w.image,
		CopyDir:     dir,
		Memory:      w.memory,
		NanoCPUs:    w.nanoCPUs,
		PidsLimit:   w.pidsLimit,
		NetworkMode: "none",
	})
	if err != nil {
		output.Write(fmt.Sprintf("could not start sandbox: %v\n", w.describe(runCtx, err)))
		return StatusFailed
	}
	defer func() {
		if err := sandbox.Close(); err != nil {
			slog.Warn("sandbox cleanup failed", "run_id", run.ID, "error", err)
		}
	}()

	for index, test := range lab.Tests {
		if strings.TrimSpace(test) == "" {
			continue
		}
		output.Write(fmt.Sprintf("> test %d: %s\n", index+1, test))
		code, err := sandbox.Exec(runCtx, test, output.Write)
		if err != nil {
			output.Write(fmt.Sprintf("test %d failed to run: %v\n", index+1, w.describe(runCtx, err)))
			return StatusFailed
		}
		if code != 0 {
			output.Write(fmt.Sprintf("test %d exited with code %d\n", index+1, code))
			return StatusFailed
		}
	}
	return StatusPassed
}

// describe turns a deadline into a readable message.
func (w *Worker) describe(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("timed out after %s", w.timeout)
	}
	return err
}

func (w *Worker) complete(ctx context.Context, run *model.LabRun, status, output string) error {
	result := model.LabResult{
		RunID:      run.ID,
		UserID:     run.UserID,
		GithubRepo: run.GithubRepo,
		LabID:      run.LabID,
		Results:    sanitizeText(output),
	}
	if err := w.repo.SaveResult(ctx, result); err != nil {
		return err
	}
	if err := w.repo.UpdateRunStatus(ctx, run.ID, status); err != nil {
		return err
	}
	eventType := "result"
	if status == StatusFailed {
		eventType = "failed"
	}
	w.emit(ctx, run.ID, eventType, output)
	return nil
}

func (w *Worker) emit(ctx context.Context, runID int64, eventType, data string) {
	if w.events == nil {
		return
	}
	if err := w.events.PublishEvent(ctx, queue.LabEvent{RunID: runID, Type: eventType, Data: data}); err != nil {
		slog.Warn("publish lab event failed", "run_id", runID, "event", eventType, "error", err)
	}
}

// sanitizeText makes output storable in a Postgres TEXT column, which
// rejects NUL bytes and invalid UTF-8 (e.g. binary test output or a
// multi-byte character cut by the output limit).
func sanitizeText(value string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(value, "\uFFFD"), "\x00", "\uFFFD")
}

// GitClone performs a shallow, non-interactive clone.
func GitClone(ctx context.Context, repoURL, dest string) error {
	cmd := exec.CommandContext(ctx, "git", "clone", "--depth", "1", "--single-branch", "--no-tags", "--", repoURL, dest)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w", strings.TrimSpace(string(output)), err)
	}
	return nil
}

// dirSize sums regular file sizes under root, excluding .git, and stops
// early once limit is exceeded.
func dirSize(root string, limit int64) (int64, error) {
	var total int64
	errLimit := errors.New("limit")
	err := filepath.WalkDir(root, func(_ string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return filepath.SkipDir
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		if total > limit {
			return errLimit
		}
		return nil
	})
	if errors.Is(err, errLimit) {
		return total, nil
	}
	return total, err
}

// cappedOutput accumulates output up to a byte limit and forwards accepted
// chunks to onChunk. Once the limit is hit it records a single notice and
// drops everything after it.
type cappedOutput struct {
	limit     int
	builder   strings.Builder
	truncated bool
	onChunk   func(string)
}

func newCappedOutput(limit int, onChunk func(string)) *cappedOutput {
	return &cappedOutput{limit: limit, onChunk: onChunk}
}

func (o *cappedOutput) Write(chunk string) {
	if o.truncated || chunk == "" {
		return
	}
	if remaining := o.limit - o.builder.Len(); len(chunk) > remaining {
		chunk = chunk[:max(remaining, 0)] + truncatedNotice
		o.truncated = true
	}
	o.builder.WriteString(chunk)
	if o.onChunk != nil {
		o.onChunk(chunk)
	}
}

func (o *cappedOutput) String() string { return o.builder.String() }
