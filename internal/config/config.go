package config

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/viper"
)

// MinCookieSecretLength is the minimum accepted length of COOKIE_SECRET.
const MinCookieSecretLength = 32

// insecureCookieSecrets are well-known values that must never sign sessions.
var insecureCookieSecrets = map[string]struct{}{
	"docpine-dev-secret": {},
	"change-me":          {},
	"changeme":           {},
	"secret":             {},
}

type Abuse struct {
	TurnstileSecret string
	// MaxActiveRuns is the number of queued or running runs one user may have at once.
	MaxActiveRuns int
}

type Logger struct {
	Directory  string
	Filename   string
	MaxSize    int
	MaxBackups int
	MaxAge     int
	Compress   bool
	Format     string
	Level      string
}

type OAuthGithub struct {
	ClientID           string
	ClientSecret       string
	CallbackURL        string
	TokenURL           string
	UserURL            string
	SessionSecret      []byte
	ForceSecure        bool
	GithubAuthorizeURL string
	// FrontendURL is where the browser is sent after a successful login.
	FrontendURL string
}

type Database struct {
	DSN string
}

type RabbitMQ struct {
	URL            string
	Queue          string
	EventsExchange string
}

type Lab struct {
	Image          string
	Timeout        time.Duration
	MemoryLimit    int64
	CPUs           float64
	PidsLimit      int64
	MaxOutputBytes int
	MaxRepoBytes   int64
}

type Config struct {
	Version          string
	Addr             string
	Port             int
	Service          string
	Abuse            *Abuse
	Logger           *Logger
	Database         *Database
	RabbitMQ         *RabbitMQ
	Lab              *Lab
	OAuthGithub      *OAuthGithub
	AllowedOrigins   []string
	TrustedProxies   []string
	BehindCloudflare bool
}

var (
	configuration *Config
	once          sync.Once
)

func loadConfig() {
	viper.SetConfigFile(".env")
	if err := viper.ReadInConfig(); err != nil {
		if !os.IsNotExist(err) && !errors.As(err, &viper.ConfigFileNotFoundError{}) {
			var pathErr *os.PathError
			if !errors.As(err, &pathErr) {
				log.Panic(err)
			}
		}
	}

	viper.AutomaticEnv()
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	// defaults for optional values
	viper.SetDefault("VERSION", "1.0.0")
	viper.SetDefault("SERVICE_NAME", "docpine")
	viper.SetDefault("ADDR", "0.0.0.0")
	viper.SetDefault("PORT", 8080)
	viper.SetDefault("LOG_DIR", "")
	viper.SetDefault("LOG_FILE", "")
	viper.SetDefault("LOG_MAX_SIZE", 100)
	viper.SetDefault("LOG_MAX_BACKUPS", 5)
	viper.SetDefault("LOG_MAX_AGE", 28)
	viper.SetDefault("LOG_COMPRESS", true)
	viper.SetDefault("LOG_FORMAT", "text")
	viper.SetDefault("LOG_LEVEL", "info")
	viper.SetDefault("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/docpine?sslmode=disable")
	viper.SetDefault("RABBITMQ_URL", "amqp://docpine:docpine@localhost:5672/")
	viper.SetDefault("RABBITMQ_QUEUE", "docpine.lab.runs")
	viper.SetDefault("RABBITMQ_EVENTS_EXCHANGE", "docpine.lab.events")
	viper.SetDefault("LAB_RUNNER_IMAGE", "alpine:3.20")
	viper.SetDefault("LAB_RUN_TIMEOUT", "10m")
	viper.SetDefault("LAB_MEMORY", int64(256*1024*1024))
	viper.SetDefault("LAB_CPUS", 1.0)
	viper.SetDefault("LAB_PIDS_LIMIT", int64(256))
	viper.SetDefault("LAB_MAX_OUTPUT_BYTES", 1<<20)
	viper.SetDefault("LAB_MAX_REPO_BYTES", int64(200<<20))
	viper.SetDefault("LAB_MAX_ACTIVE_RUNS", 1)
	viper.SetDefault("GITHUB_AUTHORIZE_URL", "https://github.com/login/oauth/authorize")
	viper.SetDefault("GITHUB_TOKEN_URL", "https://github.com/login/oauth/access_token")
	viper.SetDefault("GITHUB_USER_URL", "https://api.github.com/user")
	viper.SetDefault("FRONTEND_URL", "/")
	viper.SetDefault("BEHIND_CLOUDFLARE", false)

	required := func(key string) string {
		val := viper.GetString(key)
		if val == "" {
			log.Panic(key)
		}
		return val
	}

	configuration = &Config{
		Version: required("VERSION"),
		Addr:    viper.GetString("ADDR"),
		Port:    viper.GetInt("PORT"),
		Service: required("SERVICE_NAME"),
		Abuse: &Abuse{
			TurnstileSecret: viper.GetString("TURNSTILE_SECRET"),
			MaxActiveRuns:   viper.GetInt("LAB_MAX_ACTIVE_RUNS"),
		},
		Logger: &Logger{
			Directory:  viper.GetString("LOG_DIR"),
			Filename:   viper.GetString("LOG_FILE"),
			MaxSize:    viper.GetInt("LOG_MAX_SIZE"),
			MaxBackups: viper.GetInt("LOG_MAX_BACKUPS"),
			MaxAge:     viper.GetInt("LOG_MAX_AGE"),
			Compress:   viper.GetBool("LOG_COMPRESS"),
			Format:     viper.GetString("LOG_FORMAT"),
			Level:      viper.GetString("LOG_LEVEL"),
		},
		Database: &Database{
			DSN: viper.GetString("DATABASE_URL"),
		},
		RabbitMQ: &RabbitMQ{
			URL:            viper.GetString("RABBITMQ_URL"),
			Queue:          viper.GetString("RABBITMQ_QUEUE"),
			EventsExchange: viper.GetString("RABBITMQ_EVENTS_EXCHANGE"),
		},
		Lab: &Lab{
			Image:          viper.GetString("LAB_RUNNER_IMAGE"),
			Timeout:        viper.GetDuration("LAB_RUN_TIMEOUT"),
			MemoryLimit:    viper.GetInt64("LAB_MEMORY"),
			CPUs:           viper.GetFloat64("LAB_CPUS"),
			PidsLimit:      viper.GetInt64("LAB_PIDS_LIMIT"),
			MaxOutputBytes: viper.GetInt("LAB_MAX_OUTPUT_BYTES"),
			MaxRepoBytes:   viper.GetInt64("LAB_MAX_REPO_BYTES"),
		},
		OAuthGithub: &OAuthGithub{
			ClientID:           viper.GetString("GITHUB_CLIENT_ID"),
			ClientSecret:       viper.GetString("GITHUB_CLIENT_SECRET"),
			CallbackURL:        viper.GetString("GITHUB_CALLBACK_URL"),
			TokenURL:           viper.GetString("GITHUB_TOKEN_URL"),
			UserURL:            viper.GetString("GITHUB_USER_URL"),
			SessionSecret:      []byte(viper.GetString("COOKIE_SECRET")),
			ForceSecure:        viper.GetBool("GITHUB_FORCE_SECURE"),
			GithubAuthorizeURL: viper.GetString("GITHUB_AUTHORIZE_URL"),
			FrontendURL:        viper.GetString("FRONTEND_URL"),
		},
		AllowedOrigins:   splitList(viper.GetString("ALLOWED_ORIGINS")),
		TrustedProxies:   splitList(viper.GetString("TRUSTED_PROXIES")),
		BehindCloudflare: viper.GetBool("BEHIND_CLOUDFLARE"),
	}
}

func splitList(raw string) []string {
	values := make([]string, 0)
	for _, value := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			values = append(values, trimmed)
		}
	}
	return values
}

// ValidateAPI checks settings that only the HTTP API depends on.
func (c *Config) ValidateAPI() error {
	if err := ValidateCookieSecret(c.OAuthGithub.SessionSecret); err != nil {
		return err
	}
	for _, origin := range c.AllowedOrigins {
		if origin == "*" {
			return errors.New("ALLOWED_ORIGINS must list exact origins: '*' cannot be combined with credentialed requests")
		}
	}
	return nil
}

// ValidateCookieSecret rejects missing, short or well-known session secrets.
func ValidateCookieSecret(secret []byte) error {
	if len(secret) == 0 {
		return errors.New("COOKIE_SECRET is required")
	}
	if _, insecure := insecureCookieSecrets[string(secret)]; insecure {
		return errors.New("COOKIE_SECRET is a well-known placeholder; generate one with `openssl rand -hex 32`")
	}
	if len(secret) < MinCookieSecretLength {
		return fmt.Errorf("COOKIE_SECRET must be at least %d bytes", MinCookieSecretLength)
	}
	return nil
}

// IsTurnstileTestSecret reports whether secret is one of Cloudflare's dummy
// keys (which always pass or always fail) or is empty.
func IsTurnstileTestSecret(secret string) bool {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return true
	}
	for _, prefix := range []string{"1x0000", "2x0000", "3x0000"} {
		if strings.HasPrefix(secret, prefix) {
			return true
		}
	}
	return false
}

func GetConfig() *Config {
	once.Do(func() {
		loadConfig()
	})
	return configuration
}
