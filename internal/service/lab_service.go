package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/labib0x9/docpine/internal/model"
	"github.com/labib0x9/docpine/internal/repository"
	"github.com/labib0x9/docpine/internal/utils"
)

// RunStatusFailed is the terminal status for runs that did not pass.
const RunStatusFailed = "failed"

type Publisher interface {
	Publish(ctx context.Context, runID int64) error
}

// LabStore is the persistence the lab service needs.
type LabStore interface {
	ListLabs(ctx context.Context) ([]model.Lab, error)
	GetLab(ctx context.Context, id int64) (*model.Lab, error)
	GetUserRepo(ctx context.Context, userID int64) (string, error)
	SetUserRepo(ctx context.Context, userID int64, githubRepo string) error
	CreateRun(ctx context.Context, run model.LabRun, maxActive int, activeSince time.Time) (*model.LabRun, error)
	GetRun(ctx context.Context, id int64) (*model.LabRun, error)
	ListRuns(ctx context.Context, userID, labID int64) ([]model.LabRun, error)
	ListUserRuns(ctx context.Context, userID int64, limit int) ([]model.LabRun, error)
	UpdateRunStatus(ctx context.Context, id int64, status string) error
	GetResult(ctx context.Context, runID int64) (*model.LabResult, error)
}

type LabService interface {
	ListLabs(ctx context.Context) ([]model.Lab, error)
	GetLab(ctx context.Context, labID int64) (*model.Lab, error)
	GetRepo(ctx context.Context, userID int64) (string, error)
	SetRepo(ctx context.Context, userID int64, rawRepo string) (string, error)
	CreateRun(ctx context.Context, userID, labID int64, rawRepo string) (*model.LabRun, error)
	// The run lookups below are scoped to one lab: a run that exists but
	// belongs to another user or another lab is reported as not found.
	GetRun(ctx context.Context, userID, labID, runID int64) (*model.LabRun, error)
	ListRuns(ctx context.Context, userID, labID int64) ([]model.LabRun, error)
	// ListUserRuns lists the user's most recent runs across all labs.
	ListUserRuns(ctx context.Context, userID int64, limit int) ([]model.LabRun, error)
	// FindRun returns one of the user's runs without knowing its lab.
	FindRun(ctx context.Context, userID, runID int64) (*model.LabRun, error)
	GetResult(ctx context.Context, userID, labID, runID int64) (*model.LabResult, error)
}

// LabOptions tunes run admission.
type LabOptions struct {
	// MaxActiveRuns is how many queued or running runs a user may have; 0 disables the limit.
	MaxActiveRuns int
	// StaleAfter is how old a queued/running run may be before it stops
	// counting toward the limit, so a crashed worker cannot lock a user out.
	StaleAfter time.Duration
}

type labService struct {
	repo      LabStore
	publisher Publisher
	opts      LabOptions
	now       func() time.Time
}

func NewLabService(repo LabStore, publisher Publisher, opts LabOptions) LabService {
	if opts.StaleAfter <= 0 {
		opts.StaleAfter = time.Hour
	}
	return &labService{repo: repo, publisher: publisher, opts: opts, now: time.Now}
}

func (s *labService) ListLabs(ctx context.Context) ([]model.Lab, error) {
	return s.repo.ListLabs(ctx)
}

func (s *labService) GetLab(ctx context.Context, labID int64) (*model.Lab, error) {
	return s.repo.GetLab(ctx, labID)
}

func (s *labService) GetRepo(ctx context.Context, userID int64) (string, error) {
	repo, err := s.repo.GetUserRepo(ctx, userID)
	if errors.Is(err, repository.ErrNotFound) {
		return "", nil
	}
	return repo, err
}

func (s *labService) SetRepo(ctx context.Context, userID int64, rawRepo string) (string, error) {
	repo, ok := utils.NormalizeGithubRepo(rawRepo)
	if !ok {
		return "", ErrInvalidGithubRepo
	}
	return repo, s.repo.SetUserRepo(ctx, userID, repo)
}

// CreateRun queues a run against rawRepo, or against the user's saved repo
// when rawRepo is empty. It never changes the saved repo.
func (s *labService) CreateRun(ctx context.Context, userID, labID int64, rawRepo string) (*model.LabRun, error) {
	repo, err := s.resolveRepo(ctx, userID, rawRepo)
	if err != nil {
		return nil, err
	}
	if _, err := s.repo.GetLab(ctx, labID); err != nil {
		return nil, err
	}
	run, err := s.repo.CreateRun(
		ctx,
		model.LabRun{UserID: userID, LabID: labID, GithubRepo: repo},
		s.opts.MaxActiveRuns,
		s.now().Add(-s.opts.StaleAfter),
	)
	if errors.Is(err, repository.ErrActiveRunLimit) {
		return nil, ErrActiveRunLimit
	}
	if err != nil {
		return nil, err
	}
	if err := s.publisher.Publish(ctx, run.ID); err != nil {
		if statusErr := s.repo.UpdateRunStatus(context.WithoutCancel(ctx), run.ID, RunStatusFailed); statusErr != nil {
			slog.Error("mark unpublished run failed", "run_id", run.ID, "error", statusErr)
		}
		return nil, err
	}
	return run, nil
}

func (s *labService) resolveRepo(ctx context.Context, userID int64, rawRepo string) (string, error) {
	if rawRepo == "" {
		saved, err := s.repo.GetUserRepo(ctx, userID)
		if errors.Is(err, repository.ErrNotFound) {
			return "", ErrRepoRequired
		}
		if err != nil {
			return "", err
		}
		rawRepo = saved
	}
	repo, ok := utils.NormalizeGithubRepo(rawRepo)
	if !ok {
		return "", ErrInvalidGithubRepo
	}
	return repo, nil
}

func (s *labService) GetRun(ctx context.Context, userID, labID, runID int64) (*model.LabRun, error) {
	run, err := s.repo.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.UserID != userID || run.LabID != labID {
		return nil, repository.ErrNotFound
	}
	return run, nil
}

// ListRuns lists the user's runs of one lab; an unknown lab is not found.
func (s *labService) ListRuns(ctx context.Context, userID, labID int64) ([]model.LabRun, error) {
	if _, err := s.repo.GetLab(ctx, labID); err != nil {
		return nil, err
	}
	return s.repo.ListRuns(ctx, userID, labID)
}

// MaxRunsPage bounds ListUserRuns.
const MaxRunsPage = 100

func (s *labService) ListUserRuns(ctx context.Context, userID int64, limit int) ([]model.LabRun, error) {
	if limit <= 0 || limit > MaxRunsPage {
		limit = MaxRunsPage
	}
	return s.repo.ListUserRuns(ctx, userID, limit)
}

func (s *labService) FindRun(ctx context.Context, userID, runID int64) (*model.LabRun, error) {
	run, err := s.repo.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run.UserID != userID {
		return nil, repository.ErrNotFound
	}
	return run, nil
}

func (s *labService) GetResult(ctx context.Context, userID, labID, runID int64) (*model.LabResult, error) {
	result, err := s.repo.GetResult(ctx, runID)
	if err != nil {
		return nil, err
	}
	if result.UserID != userID || result.LabID != labID {
		return nil, repository.ErrNotFound
	}
	return result, nil
}
