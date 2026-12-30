package handler

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/labib0x9/docpine/internal/repository"
	"github.com/labib0x9/docpine/internal/service"
	"github.com/labib0x9/docpine/internal/sse"
)

type LabHandler struct {
	srv service.LabService
	hub *sse.Hub
}

func NewLabHandler(srv service.LabService, hub *sse.Hub) *LabHandler {
	return &LabHandler{srv: srv, hub: hub}
}

func (h *LabHandler) ListLabs(c *gin.Context) {
	labs, err := h.srv.ListLabs(c.Request.Context())
	if err != nil {
		writeLabError(c, err)
		return
	}
	c.JSON(http.StatusOK, labs)
}

func (h *LabHandler) GetLab(c *gin.Context) {
	labID, ok := pathID(c, "id")
	if !ok {
		return
	}
	lab, err := h.srv.GetLab(c.Request.Context(), labID)
	if err != nil {
		writeLabError(c, err)
		return
	}
	c.JSON(http.StatusOK, lab)
}

func (h *LabHandler) GetRepo(c *gin.Context) {
	userID, ok := currentUser(c)
	if !ok {
		return
	}
	repo, err := h.srv.GetRepo(c.Request.Context(), userID)
	if err != nil {
		writeLabError(c, err)
		return
	}
	c.JSON(http.StatusOK, map[string]string{"github_repo": repo})
}

func (h *LabHandler) SetRepo(c *gin.Context) {
	userID, ok := currentUser(c)
	if !ok {
		return
	}
	var request struct {
		GithubRepo string `json:"github_repo"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
		return
	}
	repo, err := h.srv.SetRepo(c.Request.Context(), userID, request.GithubRepo)
	if err != nil {
		writeLabError(c, err)
		return
	}
	c.JSON(http.StatusOK, map[string]string{"github_repo": repo})
}

func (h *LabHandler) CreateRun(c *gin.Context) {
	userID, ok := currentUser(c)
	if !ok {
		return
	}
	labID, ok := pathID(c, "id")
	if !ok {
		return
	}
	var request struct {
		GithubRepo string `json:"github_repo"`
	}
	// The body is optional: without github_repo the user's saved repo is used.
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&request); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request"})
			return
		}
	}
	run, err := h.srv.CreateRun(c.Request.Context(), userID, labID, request.GithubRepo)
	if err != nil {
		writeLabError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, run)
}

func (h *LabHandler) ListRuns(c *gin.Context) {
	userID, ok := currentUser(c)
	if !ok {
		return
	}
	labID, ok := pathID(c, "id")
	if !ok {
		return
	}
	runs, err := h.srv.ListRuns(c.Request.Context(), userID, labID)
	if err != nil {
		writeLabError(c, err)
		return
	}
	c.JSON(http.StatusOK, runs)
}

// ListUserRuns lists the caller's recent runs across all labs (?limit=1..100).
func (h *LabHandler) ListUserRuns(c *gin.Context) {
	userID, ok := currentUser(c)
	if !ok {
		return
	}
	limit := service.MaxRunsPage
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > service.MaxRunsPage {
			c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid limit"})
			return
		}
		limit = n
	}
	runs, err := h.srv.ListUserRuns(c.Request.Context(), userID, limit)
	if err != nil {
		writeLabError(c, err)
		return
	}
	c.JSON(http.StatusOK, runs)
}

// FindRun returns one of the caller's runs by id alone, so clients holding
// only a run id can discover its lab.
func (h *LabHandler) FindRun(c *gin.Context) {
	userID, ok := currentUser(c)
	if !ok {
		return
	}
	runID, ok := pathID(c, "runID")
	if !ok {
		return
	}
	run, err := h.srv.FindRun(c.Request.Context(), userID, runID)
	if err != nil {
		writeLabError(c, err)
		return
	}
	c.JSON(http.StatusOK, run)
}

func (h *LabHandler) GetRun(c *gin.Context) {
	userID, labID, runID, ok := runParams(c)
	if !ok {
		return
	}
	run, err := h.srv.GetRun(c.Request.Context(), userID, labID, runID)
	if err != nil {
		writeLabError(c, err)
		return
	}
	c.JSON(http.StatusOK, run)
}

func (h *LabHandler) GetResult(c *gin.Context) {
	userID, labID, runID, ok := runParams(c)
	if !ok {
		return
	}
	result, err := h.srv.GetResult(c.Request.Context(), userID, labID, runID)
	if err != nil {
		writeLabError(c, err)
		return
	}
	c.JSON(http.StatusOK, result)
}

func (h *LabHandler) Events(c *gin.Context) {
	userID, labID, runID, ok := runParams(c)
	if !ok {
		return
	}
	// Authorize before touching the hub so unknown or foreign run ids never
	// allocate hub state.
	run, err := h.srv.GetRun(c.Request.Context(), userID, labID, runID)
	if err != nil {
		writeLabError(c, err)
		return
	}
	events, unsubscribe := h.hub.Subscribe(runID)
	defer unsubscribe()

	c.Header("Content-Type", "text/event-stream")
	// no-transform stops compressing proxies (Next.js rewrites, CDNs) from
	// buffering the stream.
	c.Header("Cache-Control", "no-cache, no-transform")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	if len(h.hub.History(runID)) == 0 {
		// Nothing buffered in this replica (restart, eviction, or the run has
		// not started yet): replay what the database knows.
		c.SSEvent("status", run.Status)
		c.Writer.Flush()
		if isTerminal(run.Status) {
			output := ""
			if result, err := h.srv.GetResult(c.Request.Context(), userID, labID, runID); err == nil {
				output = result.Results
			}
			c.SSEvent(terminalEvent(run.Status), output)
			c.Writer.Flush()
			return
		}
	}

	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case event, open := <-events:
			if !open || event.Type == "shutdown" {
				return
			}
			c.SSEvent(event.Type, event.Data)
			c.Writer.Flush()
		case <-ticker.C:
			c.SSEvent("ping", "keepalive")
			c.Writer.Flush()
		case <-c.Request.Context().Done():
			return
		}
	}
}

func isTerminal(status string) bool {
	return status == "passed" || status == "failed"
}

// terminalEvent is the SSE event name the worker uses for a finished run.
func terminalEvent(status string) string {
	if status == "passed" {
		return "result"
	}
	return "failed"
}

func currentUser(c *gin.Context) (int64, bool) {
	userID, ok := CurrentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
	}
	return userID, ok
}

// runParams reads the caller and the :id / :runID path parameters of a
// run-scoped route, writing the error response itself when one is missing.
func runParams(c *gin.Context) (userID, labID, runID int64, ok bool) {
	if userID, ok = currentUser(c); !ok {
		return
	}
	if labID, ok = pathID(c, "id"); !ok {
		return
	}
	runID, ok = pathID(c, "runID")
	return
}

func pathID(c *gin.Context, name string) (int64, bool) {
	id, err := strconv.ParseInt(c.Param(name), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid id"})
		return 0, false
	}
	return id, true
}

func writeLabError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, repository.ErrNotFound):
		c.JSON(http.StatusNotFound, map[string]string{"error": "not found"})
	case errors.Is(err, service.ErrInvalidGithubRepo), errors.Is(err, service.ErrRepoRequired):
		c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.Is(err, service.ErrActiveRunLimit):
		c.JSON(http.StatusConflict, map[string]string{"error": "active_run_exists", "message": err.Error()})
	default:
		slog.Error("lab request failed", "path", c.FullPath(), "error", err)
		c.JSON(http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}
}
