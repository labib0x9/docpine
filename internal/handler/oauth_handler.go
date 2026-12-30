package handler

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/labib0x9/docpine/internal/service"
)

const (
	stateCookieName   = "oauth_state"
	sessionCookieName = "session"
	stateTTL          = 10 * time.Minute
	sessionTTL        = 7 * 24 * time.Hour
)

type AuthHandler struct {
	srv           service.AuthService
	secureCookies bool
	frontendURL   string
}

// NewAuthHandler builds the OAuth handlers. frontendURL is where the browser
// is sent after a successful login; it defaults to "/".
func NewAuthHandler(srv service.AuthService, secureCookies bool, frontendURL string) *AuthHandler {
	if frontendURL == "" {
		frontendURL = "/"
	}
	return &AuthHandler{srv: srv, secureCookies: secureCookies, frontendURL: frontendURL}
}

func (h *AuthHandler) Login(c *gin.Context) {
	state, authorizeURL, err := h.srv.Login(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, map[string]string{"error": "could not start login"})
		return
	}
	c.SetCookieData(h.cookie(stateCookieName, state, int(stateTTL.Seconds())))
	c.Redirect(http.StatusFound, authorizeURL)
}

func (h *AuthHandler) Callback(c *gin.Context) {
	if providerError, ok := c.GetQuery("error"); ok {
		code := "login_failed"
		if providerError == "access_denied" {
			code = "access_denied"
		}
		h.callbackError(c, http.StatusBadRequest, code, providerError)
		return
	}
	code, state := c.Query("code"), c.Query("state")
	if code == "" || state == "" {
		h.callbackError(c, http.StatusBadRequest, "invalid_request", "missing code or state")
		return
	}
	cookie, err := c.Request.Cookie(stateCookieName)
	h.clearCookie(c, stateCookieName)
	if err != nil {
		h.callbackError(c, http.StatusBadRequest, "invalid_state", "invalid oauth state")
		return
	}
	session, err := h.srv.Callback(c.Request.Context(), service.CallbackInput{
		StateCookie: cookie.Value,
		Code:        code,
		State:       state,
		UserAgent:   c.Request.UserAgent(),
		SessionTTL:  sessionTTL,
	})
	if err != nil {
		switch {
		case errors.Is(err, service.ErrInvalidAuthState):
			h.callbackError(c, http.StatusBadRequest, "invalid_state", err.Error())
		case errors.Is(err, service.ErrFailedToCompleteGitHubLogin),
			errors.Is(err, service.ErrFailedToLoadGitHubProfile):
			h.callbackError(c, http.StatusBadGateway, "github_unavailable", err.Error())
		default:
			h.callbackError(c, http.StatusInternalServerError, "login_failed", service.ErrFailedToCreateSession.Error())
		}
		return
	}

	c.SetCookieData(h.cookie(sessionCookieName, session, int(sessionTTL.Seconds())))
	c.Redirect(http.StatusSeeOther, h.frontendURL)
}

// callbackError sends the browser back to the frontend's login page with a
// short error code, since the callback is a top-level navigation and a JSON
// body would strand the user on the API origin. Without a configured
// frontend URL it falls back to JSON.
func (h *AuthHandler) callbackError(c *gin.Context, status int, code, message string) {
	target, err := url.Parse(h.frontendURL)
	if err != nil || !target.IsAbs() {
		c.JSON(status, map[string]string{"error": message})
		return
	}
	target.Path = strings.TrimSuffix(target.Path, "/") + "/login"
	target.RawQuery = url.Values{"error": {code}}.Encode()
	target.Fragment = ""
	c.Redirect(http.StatusSeeOther, target.String())
}

func (h *AuthHandler) Logout(c *gin.Context) {
	cookie, err := c.Request.Cookie(sessionCookieName)
	h.clearCookie(c, sessionCookieName)
	h.clearCookie(c, stateCookieName)
	if err != nil {
		c.AbortWithStatus(http.StatusNoContent)
		return
	}
	if err := h.srv.Logout(c.Request.Context(), cookie.Value); err != nil {
		c.JSON(http.StatusInternalServerError, map[string]string{"error": "could not logout"})
		return
	}
	c.AbortWithStatus(http.StatusNoContent)
}

func (h *AuthHandler) cookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   h.secureCookies,
		SameSite: http.SameSiteLaxMode,
	}
}

func (h *AuthHandler) clearCookie(c *gin.Context, name string) {
	cookie := h.cookie(name, "", -1)
	cookie.Expires = time.Unix(1, 0)
	c.SetCookieData(cookie)
}
