// Package server wires the HTTP routes of the Docpine API.
package server

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/labib0x9/docpine/internal/abuse"
	"github.com/labib0x9/docpine/internal/handler"
	"github.com/labib0x9/docpine/internal/middleware"
	"github.com/labib0x9/docpine/internal/queue"
	"github.com/labib0x9/docpine/internal/service"
	"github.com/labib0x9/docpine/internal/sse"
)

// Deps holds everything the router needs.
type Deps struct {
	AuthService      service.AuthService
	LabService       service.LabService
	Sessions         handler.SessionStore
	Hub              *sse.Hub
	Turnstile        *abuse.TurnstileValidator
	SessionSecret    []byte
	SecureCookies    bool
	FrontendURL      string
	AllowedOrigins   []string
	TrustedProxies   []string
	BehindCloudflare bool
}

// NewRouter builds the API engine.
func NewRouter(deps Deps) (*gin.Engine, error) {
	engine := gin.New()
	// Trust X-Forwarded-For only from configured proxies (none by default),
	// so clients cannot spoof the IP used for abuse checks.
	if err := engine.SetTrustedProxies(deps.TrustedProxies); err != nil {
		return nil, err
	}
	if deps.BehindCloudflare {
		engine.TrustedPlatform = gin.PlatformCloudflare
	}
	engine.Use(
		gin.Recovery(),
		middleware.RequestID(),
		middleware.Logger(),
		middleware.Cors(deps.AllowedOrigins),
	)

	authHandler := handler.NewAuthHandler(deps.AuthService, deps.SecureCookies, deps.FrontendURL)
	labHandler := handler.NewLabHandler(deps.LabService, deps.Hub)
	// turnstile := middleware.Turnstile(deps.Turnstile)

	engine.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	v1 := engine.Group("/v1")
	{
		auth := v1.Group("/auth")
		{
			// Both verbs start OAuth, so both must pass the same challenge.
			// auth.POST("/login", turnstile, authHandler.Login)
			// auth.GET("/login", turnstile, authHandler.Login)
			auth.POST("/login", authHandler.Login)
			auth.GET("/login", authHandler.Login)
			auth.GET("/callback", authHandler.Callback)
			auth.POST("/callback", authHandler.Callback)
			auth.POST("/logout", authHandler.Logout)
		}

		// The lab catalogue is public so visitors can browse before signing in.
		v1.GET("/labs", labHandler.ListLabs)
		v1.GET("/labs/:id", labHandler.GetLab)

		protected := v1.Group("")
		protected.Use(handler.RequireAuth(deps.SessionSecret, deps.Sessions))
		{
			protected.GET("/me", authHandler.Me)
			protected.PUT("/me/repo", labHandler.SetRepo)
			protected.GET("/me/repo", labHandler.GetRepo)
			// protected.POST("/labs/:id/runs", turnstile, labHandler.CreateRun)
			protected.POST("/labs/:id/runs", labHandler.CreateRun)
			protected.GET("/runs", labHandler.ListUserRuns)
			protected.GET("/runs/:runID", labHandler.FindRun)
			protected.GET("/labs/:id/runs", labHandler.ListRuns)
			protected.GET("/labs/:id/runs/:runID", labHandler.GetRun)
			protected.GET("/labs/:id/runs/:runID/result", labHandler.GetResult)
			protected.GET("/labs/:id/runs/:runID/events", labHandler.Events)
		}
	}
	return engine, nil
}

// EventBridge feeds worker events from RabbitMQ into the SSE hub.
func EventBridge(hub *sse.Hub) queue.EventHandler {
	return func(_ context.Context, event queue.LabEvent) error {
		sseEvent := sse.Event{Type: event.Type, Data: event.Data}
		if event.Type == "result" || event.Type == "failed" {
			hub.Finish(event.RunID, sseEvent)
			return nil
		}
		hub.Publish(event.RunID, sseEvent)
		return nil
	}
}
