package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labib0x9/docpine/internal/config"
	"github.com/labib0x9/docpine/internal/queue"
	"github.com/labib0x9/docpine/internal/repository"
	"github.com/labib0x9/docpine/internal/runner"
	"github.com/labib0x9/docpine/internal/worker"
	"github.com/labib0x9/docpine/pkg/logger"
	_ "github.com/lib/pq"
)

// shutdownGrace bounds how long an in-flight run may take to wind down.
const shutdownGrace = 30 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "docpine-worker: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := config.GetConfig()

	logCloser, err := logger.Setup(cfg.Logger)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize logger: %v\n", err)
	}
	if logCloser != nil {
		defer logCloser.Close()
	}

	db, err := sqlx.Connect("postgres", cfg.Database.DSN)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer db.Close()

	queueClient, err := queue.New(cfg.RabbitMQ.URL, cfg.RabbitMQ.Queue, cfg.RabbitMQ.EventsExchange)
	if err != nil {
		return fmt.Errorf("connect to rabbitmq: %w", err)
	}
	defer queueClient.Close()

	dockerRunner, err := runner.New()
	if err != nil {
		return fmt.Errorf("initialize docker runner: %w", err)
	}
	defer dockerRunner.Close()

	labWorker := worker.New(repository.NewLabRepository(db), queueClient, worker.DockerRunner{Runner: dockerRunner}, cfg.Lab)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- queueClient.Consume(ctx, labWorker.Process)
	}()

	slog.Info("Docpine worker ready", "queue", cfg.RabbitMQ.Queue, "events", cfg.RabbitMQ.EventsExchange)

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	var runErr error
	select {
	case <-quit:
		cancel()
		// Wait for the in-flight job to requeue itself before closing the
		// connections it is using.
		select {
		case <-done:
		case <-time.After(shutdownGrace):
			slog.Warn("worker shutdown timed out waiting for in-flight job")
		}
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("worker stopped", "error", err)
			runErr = err
		}
	}

	slog.Info("Docpine worker shutdown complete")
	return runErr
}
