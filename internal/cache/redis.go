// Package cache implements shortener.Cache on Redis.
package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/matinnak/url-shortener/internal/shortener"
)

const keyPrefix = "link:"

// NewClient creates a Redis client from a URL such as redis://localhost:6379/0.
// Timeouts are short on purpose: a slow cache should never slow down redirects.
func NewClient(redisURL string) (*redis.Client, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	opts.DialTimeout = 2 * time.Second
	opts.ReadTimeout = 500 * time.Millisecond
	opts.WriteTimeout = 500 * time.Millisecond
	return redis.NewClient(opts), nil
}

// cachedLink is the subset of a link needed to serve a redirect.
type cachedLink struct {
	ID          int64      `json:"id"`
	Code        string     `json:"code"`
	OriginalURL string     `json:"url"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
}

// Redis implements shortener.Cache.
type Redis struct {
	client *redis.Client
}

// NewRedis returns a cache backed by client.
func NewRedis(client *redis.Client) *Redis {
	return &Redis{client: client}
}

var _ shortener.Cache = (*Redis)(nil)

// Get returns the cached link or shortener.ErrCacheMiss.
func (c *Redis) Get(ctx context.Context, code string) (*shortener.Link, error) {
	data, err := c.client.Get(ctx, keyPrefix+code).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, shortener.ErrCacheMiss
	}
	if err != nil {
		return nil, err
	}
	var cl cachedLink
	if err := json.Unmarshal(data, &cl); err != nil {
		return nil, fmt.Errorf("decode cached link: %w", err)
	}
	return &shortener.Link{ID: cl.ID, Code: cl.Code, OriginalURL: cl.OriginalURL, ExpiresAt: cl.ExpiresAt}, nil
}

// Set caches a link for ttl.
func (c *Redis) Set(ctx context.Context, link *shortener.Link, ttl time.Duration) error {
	data, err := json.Marshal(cachedLink{
		ID: link.ID, Code: link.Code, OriginalURL: link.OriginalURL, ExpiresAt: link.ExpiresAt,
	})
	if err != nil {
		return err
	}
	return c.client.Set(ctx, keyPrefix+link.Code, data, ttl).Err()
}

// Delete removes a link from the cache.
func (c *Redis) Delete(ctx context.Context, code string) error {
	return c.client.Del(ctx, keyPrefix+code).Err()
}

// Ping checks the connection to Redis.
func (c *Redis) Ping(ctx context.Context) error {
	return c.client.Ping(ctx).Err()
}
