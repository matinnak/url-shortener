// Package shortener contains the core domain logic of the URL shortener:
// creating short links, resolving them, expiration rules and click tracking.
// Storage and caching are abstracted behind small interfaces so the logic can
// be tested without PostgreSQL or Redis.
package shortener

import (
	"context"
	"errors"
	"time"
)

// Link is a shortened URL.
type Link struct {
	ID            int64
	Code          string
	OriginalURL   string
	IsCustom      bool
	ClickCount    int64
	LastClickedAt *time.Time
	ExpiresAt     *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// IsExpired reports whether the link has an expiration time that has passed.
func (l *Link) IsExpired(now time.Time) bool {
	return l.ExpiresAt != nil && !now.Before(*l.ExpiresAt)
}

// Click is a single redirect event.
type Click struct {
	LinkID    int64
	ClickedAt time.Time
	Referrer  string
	UserAgent string
}

// DailyClicks is the number of clicks on one UTC day (YYYY-MM-DD).
type DailyClicks struct {
	Date   string `json:"date"`
	Clicks int64  `json:"clicks"`
}

// ReferrerClicks is the number of clicks coming from one referrer domain.
type ReferrerClicks struct {
	Referrer string `json:"referrer"`
	Clicks   int64  `json:"clicks"`
}

// Stats summarises the clicks of a link.
type Stats struct {
	Link         *Link
	Days         int
	PeriodClicks int64
	Daily        []DailyClicks
	TopReferrers []ReferrerClicks
}

var (
	// ErrNotFound is returned when no link exists for a code.
	ErrNotFound = errors.New("link not found")
	// ErrExpired is returned when a link exists but its expiration time has passed.
	ErrExpired = errors.New("link has expired")
	// ErrCodeTaken is returned when a short code or custom alias is already in use.
	ErrCodeTaken = errors.New("short code is already in use")
	// ErrCacheMiss is returned by a Cache when the code is not cached.
	ErrCacheMiss = errors.New("cache miss")
)

// Repository persists links and clicks (implemented by internal/postgres).
type Repository interface {
	Create(ctx context.Context, link *Link) error
	GetByCode(ctx context.Context, code string) (*Link, error)
	UpdateExpiration(ctx context.Context, code string, expiresAt *time.Time) (*Link, error)
	Delete(ctx context.Context, code string) error
	RecordClicks(ctx context.Context, clicks []Click) error
	ClickStats(ctx context.Context, linkID int64, since time.Time) ([]DailyClicks, []ReferrerClicks, error)
	DeleteExpired(ctx context.Context, before time.Time) (int64, error)
}

// Cache stores links for fast redirects (implemented by internal/cache).
type Cache interface {
	Get(ctx context.Context, code string) (*Link, error)
	Set(ctx context.Context, link *Link, ttl time.Duration) error
	Delete(ctx context.Context, code string) error
}

// ClickTracker receives click events; it must not block the redirect.
type ClickTracker interface {
	Track(click Click)
}
