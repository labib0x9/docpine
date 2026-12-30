package middleware

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/labib0x9/docpine/internal/abuse"
)

func Turnstile(validator *abuse.TurnstileValidator) gin.HandlerFunc {
	return func(c *gin.Context) {
		if validator == nil || !validator.IsEnabled() {
			c.Next()
			return
		}
		token := turnstileToken(c)
		if token == "" {
			c.AbortWithStatusJSON(http.StatusPreconditionRequired, map[string]string{"error": "turnstile token is required"})
			return
		}
		// c.ClientIP honours the engine's trusted proxies / trusted platform
		// (e.g. Cloudflare), so a client cannot spoof its address with headers.
		if err := validator.Verify(c.Request.Context(), token, c.ClientIP()); err != nil {
			if errors.Is(err, abuse.ErrTurnstileMissing) {
				c.AbortWithStatusJSON(http.StatusPreconditionRequired, map[string]string{"error": "turnstile token is required"})
				return
			}
			c.AbortWithStatusJSON(http.StatusBadRequest, map[string]string{"error": "turnstile verification failed"})
			return
		}
		c.Next()
	}
}

func turnstileToken(c *gin.Context) string {
	if token := c.GetHeader("CF-Turnstile-Response"); token != "" {
		return token
	}
	if token := c.Query("cf-turnstile-response"); token != "" {
		return token
	}
	return c.PostForm("cf-turnstile-response")
}
