package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/labib0x9/docpine/internal/model"
	"github.com/labib0x9/docpine/internal/repository"
	"github.com/labib0x9/docpine/internal/service"
)

const userIDKey = "docpine_user_id"

// SessionStore resolves a session cookie to a live server-side session.
type SessionStore interface {
	GetSessionByToken(ctx context.Context, token string) (*model.Session, error)
}

// RequireAuth accepts a request only when its session cookie is correctly
// signed and still has a live row in the sessions table, so logout and
// server-side revocation take effect immediately.
func RequireAuth(secret []byte, store SessionStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		cookie, err := c.Request.Cookie(sessionCookieName)
		if err != nil || store == nil {
			abortUnauthorized(c)
			return
		}
		// Check the signature first so forged or garbage cookies never reach the database.
		if _, err := service.ParseSessionToken(secret, cookie.Value); err != nil {
			abortUnauthorized(c)
			return
		}
		session, err := store.GetSessionByToken(c.Request.Context(), cookie.Value)
		if err != nil {
			if !errors.Is(err, repository.ErrNotFound) {
				slog.Error("session lookup failed", "error", err)
				c.AbortWithStatusJSON(http.StatusInternalServerError, map[string]string{"error": "internal error"})
				return
			}
			abortUnauthorized(c)
			return
		}
		c.Set(userIDKey, session.UserID)
		c.Next()
	}
}

func abortUnauthorized(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
}

func CurrentUserID(c *gin.Context) (int64, bool) {
	value, ok := c.Get(userIDKey)
	if !ok {
		return 0, false
	}
	id, ok := value.(int64)
	return id, ok
}
