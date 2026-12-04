// Package config loads settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds every runtime setting of the service.
type Config struct {
	Port             string
	BaseURL          string // public base URL used to build short links
	DatabaseURL      string
	RedisURL         string
	CodeLength       int
	CacheTTL         time.Duration
	CleanupInterval  time.Duration // how often expired links are purged
	ExpiredRetention time.Duration // how long expired links are kept (they answer 410 Gone meanwhile)
	ShutdownTimeout  time.Duration
	LogLevel         string
}

// Load reads the configuration from the environment and validates it.
func Load() (Config, error) {
	var errs []error
	cfg := Config{
		Port:             getEnv("PORT", "8080"),
		DatabaseURL:      getEnv("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/url_shortener?sslmode=disable"),
		RedisURL:         getEnv("REDIS_URL", "redis://localhost:6379/0"),
		CodeLength:       getInt("CODE_LENGTH", 7, &errs),
		CacheTTL:         getDuration("CACHE_TTL", 24*time.Hour, &errs),
		CleanupInterval:  getDuration("CLEANUP_INTERVAL", time.Hour, &errs),
		ExpiredRetention: getDuration("EXPIRED_RETENTION", 7*24*time.Hour, &errs),
		ShutdownTimeout:  getDuration("SHUTDOWN_TIMEOUT", 15*time.Second, &errs),
		LogLevel:         strings.ToLower(getEnv("LOG_LEVEL", "info")),
	}
	cfg.BaseURL = strings.TrimRight(getEnv("BASE_URL", "http://localhost:"+cfg.Port), "/")

	if u, err := url.Parse(cfg.BaseURL); err != nil || u.Scheme == "" || u.Host == "" {
		errs = append(errs, fmt.Errorf("BASE_URL must be an absolute URL, got %q", cfg.BaseURL))
	}
	if cfg.CodeLength < 4 || cfg.CodeLength > 16 {
		errs = append(errs, fmt.Errorf("CODE_LENGTH must be between 4 and 16, got %d", cfg.CodeLength))
	}
	return cfg, errors.Join(errs...)
}

// Host returns the host name of BaseURL (used to block self-referencing links).
func (c Config) Host() string {
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func getInt(key string, fallback int, errs *[]error) int {
	raw := getEnv(key, "")
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s must be an integer, got %q", key, raw))
		return fallback
	}
	return n
}

func getDuration(key string, fallback time.Duration, errs *[]error) time.Duration {
	raw := getEnv(key, "")
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		*errs = append(*errs, fmt.Errorf("%s must be a positive duration such as 30s or 1h, got %q", key, raw))
		return fallback
	}
	return d
}
