package shortener_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/matinnak/url-shortener/internal/memory"
	"github.com/matinnak/url-shortener/internal/shortener"
)

// clock is a controllable time source shared by the service, repo and cache.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type clickSink struct {
	mu     sync.Mutex
	clicks []shortener.Click
}

func (s *clickSink) Track(c shortener.Click) {
	s.mu.Lock()
	s.clicks = append(s.clicks, c)
	s.mu.Unlock()
}

type fixture struct {
	svc    *shortener.Service
	repo   *memory.Repository
	cache  *memory.Cache
	clicks *clickSink
	clock  *clock
}

func newFixture(t *testing.T, opts shortener.Options) *fixture {
	t.Helper()
	clk := &clock{t: time.Date(2026, 3, 10, 9, 0, 0, 0, time.UTC)}
	repo := memory.NewRepository()
	repo.Now = clk.Now
	cache := memory.NewCache()
	cache.Now = clk.Now
	clicks := &clickSink{}
	opts.Now = clk.Now
	opts.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if opts.BlockedHosts == nil {
		opts.BlockedHosts = []string{"sho.rt"}
	}
	return &fixture{
		svc:  shortener.NewService(repo, cache, clicks, opts),
		repo: repo, cache: cache, clicks: clicks, clock: clk,
	}
}

func fieldsOf(t *testing.T, err error) []string {
	t.Helper()
	var verr *shortener.ValidationError
	if !errors.As(err, &verr) {
		t.Fatalf("expected *ValidationError, got %v", err)
	}
	fields := make([]string, len(verr.Fields))
	for i, f := range verr.Fields {
		fields[i] = f.Field
	}
	return fields
}

func TestCreateGeneratesCode(t *testing.T) {
	f := newFixture(t, shortener.Options{})
	link, err := f.svc.Create(context.Background(), shortener.CreateInput{URL: "https://Example.com/docs"})
	if err != nil {
		t.Fatal(err)
	}
	if len(link.Code) != 7 || link.IsCustom || link.ID == 0 {
		t.Fatalf("unexpected link %+v", link)
	}
	if link.OriginalURL != "https://example.com/docs" {
		t.Fatalf("URL not normalized: %q", link.OriginalURL)
	}
	if link.ExpiresAt != nil {
		t.Fatalf("link should not expire")
	}
	// Created links are written to the cache right away.
	if f.cache.TTL(link.Code) != 24*time.Hour {
		t.Fatalf("cache TTL = %v, want 24h", f.cache.TTL(link.Code))
	}
}

func TestCreateWithCustomAliasAndConflict(t *testing.T) {
	f := newFixture(t, shortener.Options{})
	ctx := context.Background()

	link, err := f.svc.Create(ctx, shortener.CreateInput{URL: "https://example.com", CustomAlias: "launch-2026"})
	if err != nil {
		t.Fatal(err)
	}
	if link.Code != "launch-2026" || !link.IsCustom {
		t.Fatalf("unexpected link %+v", link)
	}

	_, err = f.svc.Create(ctx, shortener.CreateInput{URL: "https://other.com", CustomAlias: "launch-2026"})
	if !errors.Is(err, shortener.ErrCodeTaken) {
		t.Fatalf("err = %v, want ErrCodeTaken", err)
	}
}

func TestCreateRetriesOnCollision(t *testing.T) {
	codes := []string{"AAAAAAA", "AAAAAAA", "BBBBBBB"}
	i := 0
	f := newFixture(t, shortener.Options{GenerateCode: func(int) (string, error) {
		c := codes[i]
		i++
		return c, nil
	}})
	ctx := context.Background()

	first, _ := f.svc.Create(ctx, shortener.CreateInput{URL: "https://a.com"})
	second, err := f.svc.Create(ctx, shortener.CreateInput{URL: "https://b.com"})
	if err != nil {
		t.Fatal(err)
	}
	if first.Code != "AAAAAAA" || second.Code != "BBBBBBB" {
		t.Fatalf("codes = %s, %s", first.Code, second.Code)
	}
}

func TestCreateGivesUpAfterRepeatedCollisions(t *testing.T) {
	f := newFixture(t, shortener.Options{GenerateCode: func(int) (string, error) { return "SAMESAM", nil }})
	ctx := context.Background()
	if _, err := f.svc.Create(ctx, shortener.CreateInput{URL: "https://a.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Create(ctx, shortener.CreateInput{URL: "https://b.com"}); err == nil {
		t.Fatal("expected an error after repeated collisions")
	}
}

func TestCreateReportsAllValidationErrors(t *testing.T) {
	f := newFixture(t, shortener.Options{})
	_, err := f.svc.Create(context.Background(), shortener.CreateInput{
		URL: "ftp://x", CustomAlias: "a b", ExpiresIn: "1h", ExpiresAt: "2030-01-01T00:00:00Z",
	})
	got := fieldsOf(t, err)
	want := []string{"url", "custom_alias", "expires_at"}
	if len(got) != len(want) {
		t.Fatalf("fields = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("fields = %v, want %v", got, want)
		}
	}
}

func TestResolveUsesCacheAndTracksClicks(t *testing.T) {
	f := newFixture(t, shortener.Options{})
	ctx := context.Background()
	link, _ := f.svc.Create(ctx, shortener.CreateInput{URL: "https://example.com/page"})

	target, err := f.svc.Resolve(ctx, link.Code, shortener.ClickInfo{Referrer: "https://news.site/item", UserAgent: "test-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if target != "https://example.com/page" {
		t.Fatalf("target = %q", target)
	}
	if f.cache.Hits != 1 {
		t.Fatalf("cache hits = %d, want 1", f.cache.Hits)
	}
	if len(f.clicks.clicks) != 1 {
		t.Fatalf("tracked %d clicks, want 1", len(f.clicks.clicks))
	}
	c := f.clicks.clicks[0]
	if c.LinkID != link.ID || c.Referrer != "https://news.site/item" || c.UserAgent != "test-agent" || !c.ClickedAt.Equal(f.clock.Now()) {
		t.Fatalf("unexpected click %+v", c)
	}
}

func TestResolveFillsCacheOnMiss(t *testing.T) {
	f := newFixture(t, shortener.Options{CacheTTL: time.Hour})
	ctx := context.Background()
	link, _ := f.svc.Create(ctx, shortener.CreateInput{URL: "https://example.com"})
	_ = f.cache.Delete(ctx, link.Code)

	if _, err := f.svc.Resolve(ctx, link.Code, shortener.ClickInfo{}); err != nil {
		t.Fatal(err)
	}
	if f.cache.Hits != 0 || f.cache.TTL(link.Code) != time.Hour {
		t.Fatalf("hits = %d, ttl = %v; want a miss followed by a 1h cache fill", f.cache.Hits, f.cache.TTL(link.Code))
	}
}

func TestCacheTTLNeverOutlivesExpiration(t *testing.T) {
	f := newFixture(t, shortener.Options{CacheTTL: 24 * time.Hour})
	link, err := f.svc.Create(context.Background(), shortener.CreateInput{URL: "https://example.com", ExpiresIn: "30m"})
	if err != nil {
		t.Fatal(err)
	}
	if ttl := f.cache.TTL(link.Code); ttl != 30*time.Minute {
		t.Fatalf("cache TTL = %v, want 30m", ttl)
	}
}

func TestResolveExpiredLink(t *testing.T) {
	f := newFixture(t, shortener.Options{})
	ctx := context.Background()
	link, _ := f.svc.Create(ctx, shortener.CreateInput{URL: "https://example.com", ExpiresIn: "1h"})

	f.clock.Advance(59 * time.Minute)
	if _, err := f.svc.Resolve(ctx, link.Code, shortener.ClickInfo{}); err != nil {
		t.Fatalf("link should still work: %v", err)
	}

	f.clock.Advance(time.Minute)
	if _, err := f.svc.Resolve(ctx, link.Code, shortener.ClickInfo{}); !errors.Is(err, shortener.ErrExpired) {
		t.Fatalf("err = %v, want ErrExpired", err)
	}
	if len(f.clicks.clicks) != 1 {
		t.Fatalf("expired redirects must not be tracked, got %d clicks", len(f.clicks.clicks))
	}
}

func TestResolveUnknownAndInvalidCodes(t *testing.T) {
	f := newFixture(t, shortener.Options{})
	ctx := context.Background()
	for _, code := range []string{"nope123", "bad code!", ""} {
		if _, err := f.svc.Resolve(ctx, code, shortener.ClickInfo{}); !errors.Is(err, shortener.ErrNotFound) {
			t.Fatalf("Resolve(%q) err = %v, want ErrNotFound", code, err)
		}
	}
}

// failingCache simulates a Redis outage.
type failingCache struct{}

func (failingCache) Get(context.Context, string) (*shortener.Link, error) {
	return nil, errors.New("connection refused")
}
func (failingCache) Set(context.Context, *shortener.Link, time.Duration) error {
	return errors.New("connection refused")
}
func (failingCache) Delete(context.Context, string) error { return errors.New("connection refused") }

func TestRedirectsSurviveCacheOutage(t *testing.T) {
	repo := memory.NewRepository()
	svc := shortener.NewService(repo, failingCache{}, nil, shortener.Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ctx := context.Background()

	link, err := svc.Create(ctx, shortener.CreateInput{URL: "https://example.com"})
	if err != nil {
		t.Fatal(err)
	}
	target, err := svc.Resolve(ctx, link.Code, shortener.ClickInfo{})
	if err != nil || target != "https://example.com" {
		t.Fatalf("Resolve = %q, %v", target, err)
	}
	if err := svc.Delete(ctx, link.Code); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateExpiration(t *testing.T) {
	f := newFixture(t, shortener.Options{})
	ctx := context.Background()
	link, _ := f.svc.Create(ctx, shortener.CreateInput{URL: "https://example.com", ExpiresIn: "1h"})

	// Let it expire, then extend it: the link works again and the stale cache entry is gone.
	f.clock.Advance(2 * time.Hour)
	if _, err := f.svc.Resolve(ctx, link.Code, shortener.ClickInfo{}); !errors.Is(err, shortener.ErrExpired) {
		t.Fatalf("err = %v, want ErrExpired", err)
	}
	updated, err := f.svc.UpdateExpiration(ctx, link.Code, shortener.UpdateExpirationInput{ExpiresIn: "7d"})
	if err != nil {
		t.Fatal(err)
	}
	if want := f.clock.Now().Add(7 * 24 * time.Hour); !updated.ExpiresAt.Equal(want) {
		t.Fatalf("expires_at = %v, want %v", updated.ExpiresAt, want)
	}
	if f.cache.TTL(link.Code) != 0 {
		t.Fatal("cache entry should be invalidated")
	}
	if _, err := f.svc.Resolve(ctx, link.Code, shortener.ClickInfo{}); err != nil {
		t.Fatalf("extended link should resolve: %v", err)
	}

	removed, err := f.svc.UpdateExpiration(ctx, link.Code, shortener.UpdateExpirationInput{RemoveExpiry: true})
	if err != nil || removed.ExpiresAt != nil {
		t.Fatalf("remove expiry: %+v, %v", removed, err)
	}

	if _, err := f.svc.UpdateExpiration(ctx, link.Code, shortener.UpdateExpirationInput{}); err == nil {
		t.Fatal("empty update should fail")
	}
	if _, err := f.svc.UpdateExpiration(ctx, "missing", shortener.UpdateExpirationInput{ExpiresIn: "1h"}); !errors.Is(err, shortener.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestDelete(t *testing.T) {
	f := newFixture(t, shortener.Options{})
	ctx := context.Background()
	link, _ := f.svc.Create(ctx, shortener.CreateInput{URL: "https://example.com"})

	if err := f.svc.Delete(ctx, link.Code); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Resolve(ctx, link.Code, shortener.ClickInfo{}); !errors.Is(err, shortener.ErrNotFound) {
		t.Fatalf("deleted link must not resolve from cache or DB, err = %v", err)
	}
	if err := f.svc.Delete(ctx, link.Code); !errors.Is(err, shortener.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestStatsFillsMissingDays(t *testing.T) {
	f := newFixture(t, shortener.Options{})
	ctx := context.Background()
	link, _ := f.svc.Create(ctx, shortener.CreateInput{URL: "https://example.com"})

	now := f.clock.Now()
	_ = f.repo.RecordClicks(ctx, []shortener.Click{
		{LinkID: link.ID, ClickedAt: now, Referrer: "https://t.co/x"},
		{LinkID: link.ID, ClickedAt: now, Referrer: ""},
		{LinkID: link.ID, ClickedAt: now.AddDate(0, 0, -2), Referrer: "https://t.co/y"},
		{LinkID: link.ID, ClickedAt: now.AddDate(0, 0, -10)}, // outside the window
	})

	stats, err := f.svc.Stats(ctx, link.Code, 3)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Link.ClickCount != 4 || stats.PeriodClicks != 3 {
		t.Fatalf("total = %d, period = %d", stats.Link.ClickCount, stats.PeriodClicks)
	}
	want := []shortener.DailyClicks{{Date: "2026-03-08", Clicks: 1}, {Date: "2026-03-09", Clicks: 0}, {Date: "2026-03-10", Clicks: 2}}
	if len(stats.Daily) != 3 {
		t.Fatalf("daily = %+v", stats.Daily)
	}
	for i := range want {
		if stats.Daily[i] != want[i] {
			t.Fatalf("daily = %+v, want %+v", stats.Daily, want)
		}
	}
	if stats.TopReferrers[0] != (shortener.ReferrerClicks{Referrer: "t.co", Clicks: 2}) {
		t.Fatalf("top referrers = %+v", stats.TopReferrers)
	}

	if _, err := f.svc.Stats(ctx, link.Code, 0); err == nil {
		t.Fatal("days=0 should fail validation")
	}
}

func TestPurgeExpired(t *testing.T) {
	f := newFixture(t, shortener.Options{})
	ctx := context.Background()
	old, _ := f.svc.Create(ctx, shortener.CreateInput{URL: "https://a.com", ExpiresIn: "1h"})
	recent, _ := f.svc.Create(ctx, shortener.CreateInput{URL: "https://b.com", ExpiresIn: "60h"})
	forever, _ := f.svc.Create(ctx, shortener.CreateInput{URL: "https://c.com"})

	f.clock.Advance(72 * time.Hour)
	n, err := f.svc.PurgeExpired(ctx, 24*time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("purged %d, %v; want 1", n, err)
	}
	if _, err := f.svc.Get(ctx, old.Code); !errors.Is(err, shortener.ErrNotFound) {
		t.Fatal("link expired 71h ago should be purged")
	}
	for _, code := range []string{recent.Code, forever.Code} {
		if _, err := f.svc.Get(ctx, code); err != nil {
			t.Fatalf("%s should be kept: %v", code, err)
		}
	}
}
