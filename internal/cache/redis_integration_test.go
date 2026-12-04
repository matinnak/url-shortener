//go:build integration

package cache_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/matinnak/url-shortener/internal/cache"
	"github.com/matinnak/url-shortener/internal/shortener"
)

// Run with: TEST_REDIS_URL=redis://localhost:6379/1 go test -tags integration ./...
func TestRedisCache(t *testing.T) {
	url := os.Getenv("TEST_REDIS_URL")
	if url == "" {
		t.Skip("TEST_REDIS_URL is not set")
	}
	client, err := cache.NewClient(url)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	c := cache.NewRedis(client)
	ctx := context.Background()

	if err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	_ = c.Delete(ctx, "it-code")

	if _, err := c.Get(ctx, "it-code"); !errors.Is(err, shortener.ErrCacheMiss) {
		t.Fatalf("err = %v, want ErrCacheMiss", err)
	}

	expires := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	link := &shortener.Link{ID: 42, Code: "it-code", OriginalURL: "https://example.com/x", ExpiresAt: &expires}
	if err := c.Set(ctx, link, time.Minute); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(ctx, "it-code")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != 42 || got.OriginalURL != link.OriginalURL || got.ExpiresAt == nil || !got.ExpiresAt.Equal(expires) {
		t.Fatalf("got %+v", got)
	}

	if err := c.Set(ctx, link, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if _, err := c.Get(ctx, "it-code"); !errors.Is(err, shortener.ErrCacheMiss) {
		t.Fatalf("entry should have expired, err = %v", err)
	}

	_ = c.Set(ctx, link, time.Minute)
	if err := c.Delete(ctx, "it-code"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, "it-code"); !errors.Is(err, shortener.ErrCacheMiss) {
		t.Fatalf("deleted entry still cached, err = %v", err)
	}
}
