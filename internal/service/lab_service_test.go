package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/labib0x9/docpine/internal/model"
	"github.com/labib0x9/docpine/internal/repository"
)

type fakeLabStore struct {
	labs        map[int64]*model.Lab
	userRepos   map[int64]string
	runs        map[int64]*model.LabRun
	results     map[int64]*model.LabResult
	createErr   error
	statuses    map[int64]string
	lastMax     int
	lastSince   time.Time
	setRepoHits int
	lastLimit   int
}

func newFakeLabStore() *fakeLabStore {
	return &fakeLabStore{
		labs:      map[int64]*model.Lab{1: {ID: 1, Name: "smoke", Tests: []string{"true"}}},
		userRepos: map[int64]string{},
		runs:      map[int64]*model.LabRun{},
		results:   map[int64]*model.LabResult{},
		statuses:  map[int64]string{},
	}
}

func (f *fakeLabStore) ListLabs(context.Context) ([]model.Lab, error) {
	labs := []model.Lab{}
	for _, lab := range f.labs {
		labs = append(labs, *lab)
	}
	return labs, nil
}

func (f *fakeLabStore) GetLab(_ context.Context, id int64) (*model.Lab, error) {
	if lab, ok := f.labs[id]; ok {
		return lab, nil
	}
	return nil, repository.ErrNotFound
}

func (f *fakeLabStore) GetUserRepo(_ context.Context, userID int64) (string, error) {
	if repo, ok := f.userRepos[userID]; ok {
		return repo, nil
	}
	return "", repository.ErrNotFound
}

func (f *fakeLabStore) SetUserRepo(_ context.Context, userID int64, repo string) error {
	f.setRepoHits++
	f.userRepos[userID] = repo
	return nil
}

func (f *fakeLabStore) CreateRun(_ context.Context, run model.LabRun, maxActive int, since time.Time) (*model.LabRun, error) {
	f.lastMax, f.lastSince = maxActive, since
	if f.createErr != nil {
		return nil, f.createErr
	}
	run.ID = int64(len(f.runs) + 1)
	run.Status = "queued"
	f.runs[run.ID] = &run
	return &run, nil
}

func (f *fakeLabStore) GetRun(_ context.Context, id int64) (*model.LabRun, error) {
	if run, ok := f.runs[id]; ok {
		return run, nil
	}
	return nil, repository.ErrNotFound
}

func (f *fakeLabStore) ListRuns(_ context.Context, userID, labID int64) ([]model.LabRun, error) {
	runs := []model.LabRun{}
	for _, run := range f.runs {
		if run.UserID == userID && run.LabID == labID {
			runs = append(runs, *run)
		}
	}
	return runs, nil
}

func (f *fakeLabStore) ListUserRuns(_ context.Context, userID int64, limit int) ([]model.LabRun, error) {
	f.lastLimit = limit
	runs := []model.LabRun{}
	for _, run := range f.runs {
		if run.UserID == userID {
			runs = append(runs, *run)
		}
	}
	return runs, nil
}

func (f *fakeLabStore) UpdateRunStatus(_ context.Context, id int64, status string) error {
	f.statuses[id] = status
	return nil
}

func (f *fakeLabStore) GetResult(_ context.Context, runID int64) (*model.LabResult, error) {
	if result, ok := f.results[runID]; ok {
		return result, nil
	}
	return nil, repository.ErrNotFound
}

type fakePublisher struct {
	published []int64
	err       error
}

func (p *fakePublisher) Publish(_ context.Context, runID int64) error {
	if p.err != nil {
		return p.err
	}
	p.published = append(p.published, runID)
	return nil
}

func newTestLabService(store *fakeLabStore, pub *fakePublisher) *labService {
	srv := NewLabService(store, pub, LabOptions{MaxActiveRuns: 1, StaleAfter: time.Hour}).(*labService)
	srv.now = func() time.Time { return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC) }
	return srv
}

func TestCreateRunQueuesAndPublishes(t *testing.T) {
	store, pub := newFakeLabStore(), &fakePublisher{}
	srv := newTestLabService(store, pub)

	run, err := srv.CreateRun(context.Background(), 9, 1, "github.com/acme/widget")
	if err != nil {
		t.Fatal(err)
	}
	if run.GithubRepo != "https://github.com/acme/widget.git" || run.UserID != 9 || run.LabID != 1 {
		t.Fatalf("run = %+v", run)
	}
	if len(pub.published) != 1 || pub.published[0] != run.ID {
		t.Fatalf("published = %v", pub.published)
	}
	if store.lastMax != 1 || !store.lastSince.Equal(time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)) {
		t.Fatalf("limit args = %d, %v", store.lastMax, store.lastSince)
	}
}

func TestCreateRunDoesNotOverwriteSavedRepo(t *testing.T) {
	store := newFakeLabStore()
	store.userRepos[9] = "https://github.com/acme/saved.git"
	srv := newTestLabService(store, &fakePublisher{})

	if _, err := srv.CreateRun(context.Background(), 9, 1, "acme/other"); err != nil {
		t.Fatal(err)
	}
	if store.setRepoHits != 0 || store.userRepos[9] != "https://github.com/acme/saved.git" {
		t.Fatalf("saved repo changed to %q", store.userRepos[9])
	}
}

func TestCreateRunFallsBackToSavedRepo(t *testing.T) {
	store := newFakeLabStore()
	store.userRepos[9] = "https://github.com/acme/saved.git"
	srv := newTestLabService(store, &fakePublisher{})

	run, err := srv.CreateRun(context.Background(), 9, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	if run.GithubRepo != "https://github.com/acme/saved.git" {
		t.Fatalf("repo = %q", run.GithubRepo)
	}
}

func TestCreateRunErrors(t *testing.T) {
	cases := []struct {
		name  string
		labID int64
		repo  string
		setup func(*fakeLabStore)
		want  error
	}{
		{"no repo anywhere", 1, "", nil, ErrRepoRequired},
		{"invalid repo", 1, "https://gitlab.com/a/b", nil, ErrInvalidGithubRepo},
		{"path traversal", 1, "acme/../etc", nil, ErrInvalidGithubRepo},
		{"unknown lab", 99, "acme/widget", nil, repository.ErrNotFound},
		{"active run limit", 1, "acme/widget", func(s *fakeLabStore) { s.createErr = repository.ErrActiveRunLimit }, ErrActiveRunLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, pub := newFakeLabStore(), &fakePublisher{}
			if tc.setup != nil {
				tc.setup(store)
			}
			_, err := newTestLabService(store, pub).CreateRun(context.Background(), 9, tc.labID, tc.repo)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v; want %v", err, tc.want)
			}
			if len(pub.published) != 0 {
				t.Fatal("nothing may be published on error")
			}
		})
	}
}

func TestCreateRunMarksRunFailedWhenPublishFails(t *testing.T) {
	store := newFakeLabStore()
	srv := newTestLabService(store, &fakePublisher{err: errors.New("broker down")})

	if _, err := srv.CreateRun(context.Background(), 9, 1, "acme/widget"); err == nil {
		t.Fatal("expected publish error")
	}
	if store.statuses[1] != RunStatusFailed {
		t.Fatalf("status = %q; want failed", store.statuses[1])
	}
}

func TestGetRunAndResultEnforceOwnershipAndLab(t *testing.T) {
	store := newFakeLabStore()
	store.labs[2] = &model.Lab{ID: 2, Name: "other"}
	store.runs[5] = &model.LabRun{ID: 5, UserID: 1, LabID: 1}
	store.results[5] = &model.LabResult{RunID: 5, UserID: 1, LabID: 1, Results: "ok"}
	srv := newTestLabService(store, &fakePublisher{})
	ctx := context.Background()

	if _, err := srv.GetRun(ctx, 1, 1, 5); err != nil {
		t.Fatalf("owner: %v", err)
	}
	if _, err := srv.GetResult(ctx, 1, 1, 5); err != nil {
		t.Fatalf("owner result: %v", err)
	}
	cases := map[string]struct{ user, lab int64 }{
		"other user": {2, 1},
		"other lab":  {1, 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := srv.GetRun(ctx, tc.user, tc.lab, 5); !errors.Is(err, repository.ErrNotFound) {
				t.Fatalf("run err = %v; want not found", err)
			}
			if _, err := srv.GetResult(ctx, tc.user, tc.lab, 5); !errors.Is(err, repository.ErrNotFound) {
				t.Fatalf("result err = %v; want not found", err)
			}
		})
	}
}

func TestListRunsIsScopedToLab(t *testing.T) {
	store := newFakeLabStore()
	store.labs[2] = &model.Lab{ID: 2, Name: "other"}
	store.runs[1] = &model.LabRun{ID: 1, UserID: 1, LabID: 1}
	store.runs[2] = &model.LabRun{ID: 2, UserID: 1, LabID: 2}
	store.runs[3] = &model.LabRun{ID: 3, UserID: 9, LabID: 1}
	srv := newTestLabService(store, &fakePublisher{})

	runs, err := srv.ListRuns(context.Background(), 1, 1)
	if err != nil || len(runs) != 1 || runs[0].ID != 1 {
		t.Fatalf("runs = %+v, %v; want only run 1", runs, err)
	}
	if _, err := srv.ListRuns(context.Background(), 1, 99); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("unknown lab err = %v; want not found", err)
	}
}

func TestListUserRunsAndFindRun(t *testing.T) {
	store := newFakeLabStore()
	store.runs[1] = &model.LabRun{ID: 1, UserID: 1, LabID: 1}
	store.runs[2] = &model.LabRun{ID: 2, UserID: 1, LabID: 2}
	store.runs[3] = &model.LabRun{ID: 3, UserID: 9, LabID: 1}
	srv := newTestLabService(store, &fakePublisher{})
	ctx := context.Background()

	runs, err := srv.ListUserRuns(ctx, 1, 0)
	if err != nil || len(runs) != 2 || store.lastLimit != MaxRunsPage {
		t.Fatalf("runs = %+v, %v, limit %d", runs, err, store.lastLimit)
	}
	if _, _ = srv.ListUserRuns(ctx, 1, 1000); store.lastLimit != MaxRunsPage {
		t.Fatalf("limit not clamped: %d", store.lastLimit)
	}
	if run, err := srv.FindRun(ctx, 1, 2); err != nil || run.LabID != 2 {
		t.Fatalf("find own run = %+v, %v", run, err)
	}
	if _, err := srv.FindRun(ctx, 1, 3); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("foreign run err = %v; want not found", err)
	}
}

func TestRepoRoundTrip(t *testing.T) {
	store := newFakeLabStore()
	srv := newTestLabService(store, &fakePublisher{})

	if repo, err := srv.GetRepo(context.Background(), 3); err != nil || repo != "" {
		t.Fatalf("empty repo = %q, %v", repo, err)
	}
	if _, err := srv.SetRepo(context.Background(), 3, "not a repo"); !errors.Is(err, ErrInvalidGithubRepo) {
		t.Fatalf("err = %v", err)
	}
	saved, err := srv.SetRepo(context.Background(), 3, "git@github.com:acme/widget.git")
	if err != nil || saved != "https://github.com/acme/widget.git" {
		t.Fatalf("saved = %q, %v", saved, err)
	}
	if repo, _ := srv.GetRepo(context.Background(), 3); repo != saved {
		t.Fatalf("repo = %q", repo)
	}
}
