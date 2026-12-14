//go:build integration

// Package integration runs Docpine against real Postgres, RabbitMQ and
// Docker using testcontainers. Run with:
//
//	go test -tags integration ./internal/integration/...
package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcrabbitmq "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
)

// environment is shared by every test in the package; containers start on
// first use and are terminated in TestMain.
type environment struct {
	db         *sqlx.DB
	rabbitURL  string
	postgres   *tcpostgres.PostgresContainer
	rabbit     *tcrabbitmq.RabbitMQContainer
	startupErr error
}

var (
	shared     environment
	sharedOnce sync.Once
)

func TestMain(m *testing.M) {
	code := m.Run()
	if shared.db != nil {
		_ = shared.db.Close()
	}
	if shared.postgres != nil {
		_ = testcontainers.TerminateContainer(shared.postgres)
	}
	if shared.rabbit != nil {
		_ = testcontainers.TerminateContainer(shared.rabbit)
	}
	os.Exit(code)
}

// env returns the shared environment with an empty database, skipping the
// test when no Docker daemon is reachable.
func env(t *testing.T) *environment {
	t.Helper()
	testcontainers.SkipIfProviderIsNotHealthy(t)
	sharedOnce.Do(func() { shared.startupErr = shared.start() })
	if shared.startupErr != nil {
		t.Fatalf("start containers: %v", shared.startupErr)
	}
	resetDatabase(t, shared.db)
	return &shared
}

func (e *environment) start() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	pg, err := tcpostgres.Run(ctx, "postgres:16-alpine",
		tcpostgres.WithDatabase("docpine"),
		tcpostgres.WithUsername("docpine"),
		tcpostgres.WithPassword("docpine"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(90*time.Second),
		),
	)
	e.postgres = pg
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return err
	}
	if e.db, err = sqlx.Connect("postgres", dsn); err != nil {
		return err
	}
	if err := migrate(ctx, e.db); err != nil {
		return err
	}

	rabbit, err := tcrabbitmq.Run(ctx, "rabbitmq:3-management-alpine")
	e.rabbit = rabbit
	if err != nil {
		return fmt.Errorf("rabbitmq: %w", err)
	}
	e.rabbitURL, err = rabbit.AmqpURL(ctx)
	return err
}

// migrate applies migrations/*.up.sql in order, exactly as the migrate service does.
func migrate(ctx context.Context, db *sqlx.DB) error {
	files, err := filepath.Glob(filepath.Join("..", "..", "migrations", "*.up.sql"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no migrations found")
	}
	sort.Strings(files)
	for _, file := range files {
		body, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, string(body)); err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(file), err)
		}
	}
	return nil
}

func resetDatabase(t *testing.T, db *sqlx.DB) {
	t.Helper()
	_, err := db.Exec(`TRUNCATE users, sessions, labs, user_repo, lab_run, lab_result RESTART IDENTITY CASCADE`)
	if err != nil {
		t.Fatalf("reset database: %v", err)
	}
}

// Fixtures ------------------------------------------------------------------

func insertUser(t *testing.T, db *sqlx.DB, githubID int64) int64 {
	t.Helper()
	var id int64
	err := db.Get(&id, `INSERT INTO users (github_id, login) VALUES ($1, $2) RETURNING id`, githubID, fmt.Sprintf("user%d", githubID))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func insertLab(t *testing.T, db *sqlx.DB, name string, tests ...string) int64 {
	t.Helper()
	var id int64
	err := db.QueryRow(`INSERT INTO labs (name, tests) VALUES ($1, $2) RETURNING id`, name, pqArray(tests)).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// uniqueName keeps RabbitMQ resources of different tests apart.
func uniqueName(t *testing.T, prefix string) string {
	return fmt.Sprintf("%s.%s.%d", prefix, t.Name(), time.Now().UnixNano())
}
