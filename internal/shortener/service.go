package shortener

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxGenerateAttempts = 5
	maxClickFieldLength = 512
)

// Options configures a Service. Zero values fall back to sensible defaults.
type Options struct {
	CodeLength   int              // length of generated codes (default 7)
	CacheTTL     time.Duration    // how long a link stays in Redis (default 24h)
	BlockedHosts []string         // hosts that may not be shortened (e.g. our own domain)
	Logger       *slog.Logger     // default slog.Default()
	Now          func() time.Time // clock, overridable in tests
	GenerateCode func(n int) (string, error)
}

// Service implements the URL shortener use cases.
type Service struct {
	repo   Repository
	cache  Cache
	clicks ClickTracker
	opts   Options
	log    *slog.Logger
}

// NewService wires a Service. cache and clicks may be nil.
func NewService(repo Repository, cache Cache, clicks ClickTracker, opts Options) *Service {
	if opts.CodeLength <= 0 {
		opts.CodeLength = 7
	}
	if opts.CacheTTL <= 0 {
		opts.CacheTTL = 24 * time.Hour
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.GenerateCode == nil {
		opts.GenerateCode = GenerateCode
	}
	return &Service{repo: repo, cache: cache, clicks: clicks, opts: opts, log: opts.Logger}
}

// CreateInput is the data needed to shorten a URL.
type CreateInput struct {
	URL         string
	CustomAlias string
	ExpiresIn   string // relative, e.g. "24h" or "7d"
	ExpiresAt   string // absolute, RFC 3339
}

// Create validates the input and stores a new short link.
func (s *Service) Create(ctx context.Context, in CreateInput) (*Link, error) {
	now := s.opts.Now()
	verr := &ValidationError{}

	normalized, err := normalizeURL(in.URL, s.opts.BlockedHosts)
	if err != nil {
		verr.add("url", err.Error())
	}
	alias := strings.TrimSpace(in.CustomAlias)
	if alias != "" {
		if err := validateAlias(alias); err != nil {
			verr.add("custom_alias", err.Error())
		}
	}
	expiresAt := resolveExpiration(in.ExpiresIn, in.ExpiresAt, now, verr)
	if err := verr.orNil(); err != nil {
		return nil, err
	}

	link := &Link{OriginalURL: normalized, ExpiresAt: expiresAt}

	if alias != "" {
		link.Code, link.IsCustom = alias, true
		if err := s.repo.Create(ctx, link); err != nil {
			return nil, err // ErrCodeTaken -> 409
		}
	} else if err := s.createWithGeneratedCode(ctx, link); err != nil {
		return nil, err
	}

	s.cacheLink(ctx, link, now)
	return link, nil
}

func (s *Service) createWithGeneratedCode(ctx context.Context, link *Link) error {
	for attempt := 1; attempt <= maxGenerateAttempts; attempt++ {
		code, err := s.opts.GenerateCode(s.opts.CodeLength)
		if err != nil {
			return err
		}
		link.Code = code
		err = s.repo.Create(ctx, link)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrCodeTaken) {
			return err
		}
		s.log.Warn("short code collision, retrying", "attempt", attempt)
	}
	return fmt.Errorf("could not generate a unique code after %d attempts", maxGenerateAttempts)
}

// ClickInfo describes the request that followed a short link.
type ClickInfo struct {
	Referrer  string
	UserAgent string
}

// Resolve returns the original URL for a code and records the click.
// It reads from the cache first and falls back to the database.
func (s *Service) Resolve(ctx context.Context, code string, info ClickInfo) (string, error) {
	if !isValidCode(code) {
		return "", ErrNotFound
	}
	now := s.opts.Now()

	link, err := s.cachedLink(ctx, code)
	if err != nil {
		link, err = s.repo.GetByCode(ctx, code)
		if err != nil {
			return "", err
		}
		s.cacheLink(ctx, link, now)
	}

	if link.IsExpired(now) {
		return "", ErrExpired
	}

	if s.clicks != nil {
		s.clicks.Track(Click{
			LinkID:    link.ID,
			ClickedAt: now.UTC(),
			Referrer:  truncate(info.Referrer, maxClickFieldLength),
			UserAgent: truncate(info.UserAgent, maxClickFieldLength),
		})
	}
	return link.OriginalURL, nil
}

// Get returns a link with its current click count (always from the database).
func (s *Service) Get(ctx context.Context, code string) (*Link, error) {
	if !isValidCode(code) {
		return nil, ErrNotFound
	}
	return s.repo.GetByCode(ctx, code)
}

// UpdateExpirationInput changes when a link expires. Exactly one field must be set.
type UpdateExpirationInput struct {
	ExpiresIn    string // relative, e.g. "7d"
	ExpiresAt    string // absolute, RFC 3339
	RemoveExpiry bool   // the link never expires
}

// UpdateExpiration extends, shortens or removes a link's expiration.
// An expired (but not yet purged) link becomes active again when extended.
func (s *Service) UpdateExpiration(ctx context.Context, code string, in UpdateExpirationInput) (*Link, error) {
	if !isValidCode(code) {
		return nil, ErrNotFound
	}
	verr := &ValidationError{}
	set := 0
	for _, provided := range []bool{in.ExpiresIn != "", in.ExpiresAt != "", in.RemoveExpiry} {
		if provided {
			set++
		}
	}
	if set != 1 {
		verr.add("expires_at", "provide exactly one of expires_in, expires_at, or expires_at: null")
		return nil, verr
	}

	var expiresAt *time.Time
	if !in.RemoveExpiry {
		expiresAt = resolveExpiration(in.ExpiresIn, in.ExpiresAt, s.opts.Now(), verr)
		if err := verr.orNil(); err != nil {
			return nil, err
		}
	}

	link, err := s.repo.UpdateExpiration(ctx, code, expiresAt)
	if err != nil {
		return nil, err
	}
	s.uncache(ctx, code)
	return link, nil
}

// Delete removes a link and its click history.
func (s *Service) Delete(ctx context.Context, code string) error {
	if !isValidCode(code) {
		return ErrNotFound
	}
	if err := s.repo.Delete(ctx, code); err != nil {
		return err
	}
	s.uncache(ctx, code)
	return nil
}

// Stats returns click analytics for the last `days` days (1-365).
func (s *Service) Stats(ctx context.Context, code string, days int) (*Stats, error) {
	if days < 1 || days > 365 {
		return nil, &ValidationError{Fields: []FieldError{{Field: "days", Message: "must be between 1 and 365"}}}
	}
	link, err := s.Get(ctx, code)
	if err != nil {
		return nil, err
	}

	today := s.opts.Now().UTC().Truncate(24 * time.Hour)
	since := today.AddDate(0, 0, -(days - 1))
	daily, referrers, err := s.repo.ClickStats(ctx, link.ID, since)
	if err != nil {
		return nil, err
	}

	// Fill days without clicks with zero so clients get a continuous series.
	byDate := make(map[string]int64, len(daily))
	for _, d := range daily {
		byDate[d.Date] = d.Clicks
	}
	stats := &Stats{Link: link, Days: days, TopReferrers: referrers, Daily: make([]DailyClicks, 0, days)}
	for i := 0; i < days; i++ {
		date := since.AddDate(0, 0, i).Format(time.DateOnly)
		stats.Daily = append(stats.Daily, DailyClicks{Date: date, Clicks: byDate[date]})
		stats.PeriodClicks += byDate[date]
	}
	if stats.TopReferrers == nil {
		stats.TopReferrers = []ReferrerClicks{}
	}
	return stats, nil
}

// PurgeExpired permanently deletes links that expired more than `retention` ago.
func (s *Service) PurgeExpired(ctx context.Context, retention time.Duration) (int64, error) {
	return s.repo.DeleteExpired(ctx, s.opts.Now().Add(-retention))
}

// RunCleanup calls PurgeExpired every interval until ctx is cancelled.
func (s *Service) RunCleanup(ctx context.Context, interval, retention time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := s.PurgeExpired(ctx, retention)
			if err != nil {
				s.log.Error("purge expired links", "error", err)
			} else if n > 0 {
				s.log.Info("purged expired links", "count", n)
			}
		}
	}
}

// --- cache helpers: cache problems are logged, never returned, so a Redis
// outage degrades performance instead of breaking redirects.

func (s *Service) cachedLink(ctx context.Context, code string) (*Link, error) {
	if s.cache == nil {
		return nil, ErrCacheMiss
	}
	link, err := s.cache.Get(ctx, code)
	if err != nil && !errors.Is(err, ErrCacheMiss) {
		s.log.Warn("cache get failed", "code", code, "error", err)
	}
	return link, err
}

func (s *Service) cacheLink(ctx context.Context, link *Link, now time.Time) {
	if s.cache == nil {
		return
	}
	ttl := s.opts.CacheTTL
	if link.ExpiresAt != nil {
		// Never keep a link in the cache longer than it is valid.
		ttl = min(ttl, link.ExpiresAt.Sub(now))
	}
	if ttl <= 0 {
		return
	}
	if err := s.cache.Set(ctx, link, ttl); err != nil {
		s.log.Warn("cache set failed", "code", link.Code, "error", err)
	}
}

func (s *Service) uncache(ctx context.Context, code string) {
	if s.cache == nil {
		return
	}
	if err := s.cache.Delete(ctx, code); err != nil {
		s.log.Warn("cache delete failed", "code", code, "error", err)
	}
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
