//go:build integration

package integration

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labib0x9/docpine/internal/model"
	"github.com/labib0x9/docpine/internal/repository"
)

func TestAuthRepositoryUsersAndSessions(t *testing.T) {
	e := env(t)
	ctx := context.Background()
	repo := repository.NewAuthRepository(e.db)

	first, err := repo.UpsertUser(ctx, model.User{GithubID: 10, Login: "old", AvatarURL: "a"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := repo.UpsertUser(ctx, model.User{GithubID: 10, Login: "new", AvatarURL: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID || second.Login != "new" {
		t.Fatalf("upsert must update in place: first=%+v second=%+v", first, second)
	}

	if err := repo.CreateSession(ctx, model.Session{Token: "live", UserID: first.ID, UserAgent: "ua", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateSession(ctx, model.Session{Token: "stale", UserID: first.ID, ExpiresAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}

	session, err := repo.GetSessionByToken(ctx, "live")
	if err != nil || session.UserID != first.ID || session.UserAgent != "ua" {
		t.Fatalf("live session = %+v, %v", session, err)
	}
	if _, err := repo.GetSessionByToken(ctx, "stale"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("expired session err = %v; want not found", err)
	}
	if _, err := repo.GetSessionByToken(ctx, "unknown"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("unknown session err = %v; want not found", err)
	}

	removed, err := repo.DeleteExpiredSessions(ctx)
	if err != nil || removed != 1 {
		t.Fatalf("removed = %d, %v; want 1", removed, err)
	}

	if err := repo.DeleteSession(ctx, "live"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetSessionByToken(ctx, "live"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatal("deleted session must be gone")
	}

	// Tokens are stored hashed, never in plain text.
	var plain int
	if err := e.db.Get(&plain, `SELECT count(*) FROM sessions WHERE token_hash = convert_to('live', 'UTF8')`); err != nil || plain != 0 {
		t.Fatalf("plain token stored: count=%d err=%v", plain, err)
	}
}

func TestLabRepositoryRunLifecycle(t *testing.T) {
	e := env(t)
	ctx := context.Background()
	repo := repository.NewLabRepository(e.db)
	userID := insertUser(t, e.db, 1)
	labID := insertLab(t, e.db, "smoke", "echo hi", "true")

	lab, err := repo.GetLab(ctx, labID)
	if err != nil || len(lab.Tests) != 2 || lab.Tests[0] != "echo hi" {
		t.Fatalf("lab = %+v, %v", lab, err)
	}

	run, err := repo.CreateRun(ctx, model.LabRun{UserID: userID, LabID: labID, GithubRepo: "https://github.com/a/b.git"}, 0, time.Time{})
	if err != nil || run.Status != "queued" {
		t.Fatalf("run = %+v, %v", run, err)
	}

	if err := repo.UpdateRunStatus(ctx, run.ID, "running"); err != nil {
		t.Fatal(err)
	}
	running, _ := repo.GetRun(ctx, run.ID)
	if running.StartedAt == nil || running.FinishedAt != nil {
		t.Fatalf("running timestamps = %+v", running)
	}
	if err := repo.UpdateRunStatus(ctx, run.ID, "passed"); err != nil {
		t.Fatal(err)
	}
	done, _ := repo.GetRun(ctx, run.ID)
	if done.Status != "passed" || done.FinishedAt == nil || !done.StartedAt.Equal(*running.StartedAt) {
		t.Fatalf("finished run = %+v", done)
	}

	result := model.LabResult{RunID: run.ID, UserID: userID, LabID: labID, GithubRepo: run.GithubRepo, Results: "first"}
	if err := repo.SaveResult(ctx, result); err != nil {
		t.Fatal(err)
	}
	result.Results = "second"
	if err := repo.SaveResult(ctx, result); err != nil {
		t.Fatal(err)
	}
	stored, err := repo.GetResult(ctx, run.ID)
	if err != nil || stored.Results != "second" {
		t.Fatalf("result = %+v, %v; SaveResult must upsert", stored, err)
	}

	if _, err := repo.GetRun(ctx, 9999); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("missing run err = %v", err)
	}
	otherLab := insertLab(t, e.db, "other", "true")
	if _, err := repo.CreateRun(ctx, model.LabRun{UserID: userID, LabID: otherLab, GithubRepo: "r"}, 0, time.Time{}); err != nil {
		t.Fatal(err)
	}
	runs, err := repo.ListRuns(ctx, userID, labID)
	if err != nil || len(runs) != 1 || runs[0].ID != run.ID {
		t.Fatalf("runs = %v, %v; want only the run of this lab", runs, err)
	}
	all, err := repo.ListUserRuns(ctx, userID, 10)
	if err != nil || len(all) != 2 || all[0].LabID != otherLab {
		t.Fatalf("user runs = %v, %v; want both labs, newest first", all, err)
	}
	if limited, _ := repo.ListUserRuns(ctx, userID, 1); len(limited) != 1 {
		t.Fatalf("limit ignored: %d runs", len(limited))
	}
	if none, _ := repo.ListUserRuns(ctx, insertUser(t, e.db, 2), 10); len(none) != 0 {
		t.Fatalf("another user sees %d runs", len(none))
	}
}

func TestLabRepositoryActiveRunLimitIsAtomic(t *testing.T) {
	e := env(t)
	repo := repository.NewLabRepository(e.db)
	userID := insertUser(t, e.db, 1)
	otherID := insertUser(t, e.db, 2)
	labID := insertLab(t, e.db, "smoke", "true")
	since := time.Now().Add(-time.Hour)

	var created, limited atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.CreateRun(context.Background(), model.LabRun{UserID: userID, LabID: labID, GithubRepo: "r"}, 1, since)
			switch {
			case err == nil:
				created.Add(1)
			case errors.Is(err, repository.ErrActiveRunLimit):
				limited.Add(1)
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if created.Load() != 1 || limited.Load() != 9 {
		t.Fatalf("created=%d limited=%d; want exactly one run admitted", created.Load(), limited.Load())
	}

	// The limit is per user.
	if _, err := repo.CreateRun(context.Background(), model.LabRun{UserID: otherID, LabID: labID, GithubRepo: "r"}, 1, since); err != nil {
		t.Fatalf("other user blocked: %v", err)
	}
}

func TestLabRepositoryActiveRunLimitIgnoresFinishedAndStaleRuns(t *testing.T) {
	e := env(t)
	ctx := context.Background()
	repo := repository.NewLabRepository(e.db)
	userID := insertUser(t, e.db, 1)
	labID := insertLab(t, e.db, "smoke", "true")
	newRun := model.LabRun{UserID: userID, LabID: labID, GithubRepo: "r"}

	first, err := repo.CreateRun(ctx, newRun, 1, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateRunStatus(ctx, first.ID, "failed"); err != nil {
		t.Fatal(err)
	}
	second, err := repo.CreateRun(ctx, newRun, 1, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("finished runs must not count: %v", err)
	}

	// second is still queued; make it look abandoned by a crashed worker.
	if _, err := e.db.Exec(`UPDATE lab_run SET created_at = now() - interval '2 hours' WHERE id = $1`, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRun(ctx, newRun, 1, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("stale runs must not count: %v", err)
	}
	if _, err := repo.CreateRun(ctx, newRun, 1, time.Now().Add(-time.Hour)); !errors.Is(err, repository.ErrActiveRunLimit) {
		t.Fatalf("fresh queued run must count, err = %v", err)
	}
}

func TestUserRepoUpsert(t *testing.T) {
	e := env(t)
	ctx := context.Background()
	repo := repository.NewLabRepository(e.db)
	userID := insertUser(t, e.db, 1)

	if _, err := repo.GetUserRepo(ctx, userID); !errors.Is(err, repository.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	for _, value := range []string{"https://github.com/a/one.git", "https://github.com/a/two.git"} {
		if err := repo.SetUserRepo(ctx, userID, value); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := repo.GetUserRepo(ctx, userID); got != "https://github.com/a/two.git" {
		t.Fatalf("repo = %q", got)
	}
}
