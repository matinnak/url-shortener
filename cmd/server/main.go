// Command server runs the URL shortener HTTP service.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/matinnak/url-shortener/internal/cache"
	"github.com/matinnak/url-shortener/internal/config"
	"github.com/matinnak/url-shortener/internal/httpapi"
	"github.com/matinnak/url-shortener/internal/postgres"
	"github.com/matinnak/url-shortener/internal/shortener"
)

func main() {
	if err := run(); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	level := slog.LevelInfo
	_ = level.UnmarshalText([]byte(cfg.LogLevel))
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// PostgreSQL: required.
	pool, err := postgres.Connect(ctx, cfg.DatabaseURL, 30)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := postgres.Migrate(ctx, pool); err != nil {
		return err
	}
	repo := postgres.NewRepository(pool)

	// Redis: optional at runtime. If it is down, redirects fall back to PostgreSQL.
	redisClient, err := cache.NewClient(cfg.RedisURL)
	if err != nil {
		return err
	}
	defer redisClient.Close()
	redisCache := cache.NewRedis(redisClient)
	if err := redisCache.Ping(ctx); err != nil {
		logger.Warn("redis unavailable, continuing without cache until it recovers", "error", err)
	}

	clicks := shortener.NewClickRecorder(repo, shortener.ClickRecorderOptions{Logger: logger})

	svc := shortener.NewService(repo, redisCache, clicks, shortener.Options{
		CodeLength:   cfg.CodeLength,
		CacheTTL:     cfg.CacheTTL,
		BlockedHosts: []string{cfg.Host()},
		Logger:       logger,
	})

	cleanupCtx, stopCleanup := context.WithCancel(context.Background())
	defer stopCleanup()
	go svc.RunCleanup(cleanupCtx, cfg.CleanupInterval, cfg.ExpiredRetention)

	srv := &http.Server{
		Addr: ":" + cfg.Port,
		Handler: httpapi.NewHandler(httpapi.Config{
			Service: svc,
			BaseURL: cfg.BaseURL,
			Logger:  logger,
			HealthChecks: []httpapi.HealthCheck{
				{Name: "postgres", Critical: true, Check: pool.Ping},
				{Name: "redis", Critical: false, Check: redisCache.Ping},
			},
		}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", srv.Addr, "base_url", cfg.BaseURL)
		serverErr <- srv.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		logger.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()

	// Stop taking requests, then flush the clicks that are still queued.
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("http shutdown", "error", err)
	}
	stopCleanup()
	if err := clicks.Close(shutdownCtx); err != nil {
		logger.Error("flush clicks", "error", err)
	}
	logger.Info("stopped", "dropped_clicks", clicks.Dropped())
	return nil
}
