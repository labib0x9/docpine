package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	"github.com/labib0x9/docpine/internal/abuse"
	"github.com/labib0x9/docpine/internal/config"
	"github.com/labib0x9/docpine/internal/queue"
	"github.com/labib0x9/docpine/internal/repository"
	"github.com/labib0x9/docpine/internal/server"
	"github.com/labib0x9/docpine/internal/service"
	"github.com/labib0x9/docpine/internal/sse"
	"github.com/labib0x9/docpine/pkg/logger"
	_ "github.com/lib/pq"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "docpine: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg := config.GetConfig()
	if err := cfg.ValidateAPI(); err != nil {
		return err
	}

	logCloser, err := logger.Setup(cfg.Logger)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize logger: %v\n", err)
	}
	if logCloser != nil {
		defer logCloser.Close()
	}
	if config.IsTurnstileTestSecret(cfg.Abuse.TurnstileSecret) {
		slog.Warn("Turnstile is disabled or using a Cloudflare test key; login and run creation are not bot-protected")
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

	authRepo := repository.NewAuthRepository(db)
	labRepo := repository.NewLabRepository(db)
	hub := sse.NewHub()

	gin.SetMode(gin.ReleaseMode)
	engine, err := server.NewRouter(server.Deps{
		AuthService: service.NewAuthService(cfg.OAuthGithub, authRepo),
		LabService: service.NewLabService(labRepo, queueClient, service.LabOptions{
			MaxActiveRuns: cfg.Abuse.MaxActiveRuns,
			// Runs older than this no longer count as active, so a crashed
			// worker cannot lock a user out indefinitely.
			StaleAfter: 2*cfg.Lab.Timeout + 5*time.Minute,
		}),
		Sessions:         authRepo,
		Hub:              hub,
		Turnstile:        abuse.NewTurnstileValidator(cfg.Abuse.TurnstileSecret),
		SessionSecret:    cfg.OAuthGithub.SessionSecret,
		SecureCookies:    cfg.OAuthGithub.ForceSecure,
		FrontendURL:      cfg.OAuthGithub.FrontendURL,
		AllowedOrigins:   cfg.AllowedOrigins,
		TrustedProxies:   cfg.TrustedProxies,
		BehindCloudflare: cfg.BehindCloudflare,
	})
	if err != nil {
		return fmt.Errorf("build router: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errorsCh := make(chan error, 2)
	go func() {
		errorsCh <- queueClient.ConsumeEvents(ctx, server.EventBridge(hub))
	}()

	srv := http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Addr, cfg.Port),
		Handler:           engine,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errorsCh <- err
		}
	}()

	slog.Info("Docpine API ready", "addr", srv.Addr, "queue", cfg.RabbitMQ.Queue)

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGTERM, syscall.SIGINT)
	var runErr error
	select {
	case <-quit:
	case err := <-errorsCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("service stopped", "error", err)
			runErr = err
		}
	}

	cancel()
	hub.Shutdown()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("server shutdown", "error", err)
	}
	slog.Info("Docpine shutdown complete")
	return runErr
}
