// Package memory provides thread-safe in-memory implementations of the
// shortener Repository and Cache. They are used by the unit tests so the
// domain and HTTP layers can be tested without PostgreSQL or Redis.
package memory

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/matinnak/url-shortener/internal/shortener"
)

// Repository is an in-memory shortener.Repository.
type Repository struct {
	mu     sync.Mutex
	nextID int64
	links  map[string]*shortener.Link
	clicks []shortener.Click
	Now    func() time.Time
}

// NewRepository returns an empty repository.
func NewRepository() *Repository {
	return &Repository{links: map[string]*shortener.Link{}, Now: time.Now}
}

func clone(l *shortener.Link) *shortener.Link {
	c := *l
	return &c
}

func (r *Repository) Create(_ context.Context, link *shortener.Link) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.links[link.Code]; exists {
		return shortener.ErrCodeTaken
	}
	r.nextID++
	now := r.Now().UTC()
	link.ID, link.CreatedAt, link.UpdatedAt = r.nextID, now, now
	r.links[link.Code] = clone(link)
	return nil
}

func (r *Repository) GetByCode(_ context.Context, code string) (*shortener.Link, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	link, ok := r.links[code]
	if !ok {
		return nil, shortener.ErrNotFound
	}
	return clone(link), nil
}

func (r *Repository) UpdateExpiration(_ context.Context, code string, expiresAt *time.Time) (*shortener.Link, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	link, ok := r.links[code]
	if !ok {
		return nil, shortener.ErrNotFound
	}
	link.ExpiresAt = expiresAt
	link.UpdatedAt = r.Now().UTC()
	return clone(link), nil
}

func (r *Repository) Delete(_ context.Context, code string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	link, ok := r.links[code]
	if !ok {
		return shortener.ErrNotFound
	}
	delete(r.links, code)
	kept := r.clicks[:0]
	for _, c := range r.clicks {
		if c.LinkID != link.ID {
			kept = append(kept, c)
		}
	}
	r.clicks = kept
	return nil
}

func (r *Repository) RecordClicks(_ context.Context, clicks []shortener.Click) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range clicks {
		for _, link := range r.links {
			if link.ID == c.LinkID {
				link.ClickCount++
				at := c.ClickedAt
				if link.LastClickedAt == nil || at.After(*link.LastClickedAt) {
					link.LastClickedAt = &at
				}
				r.clicks = append(r.clicks, c)
			}
		}
	}
	return nil
}

func (r *Repository) ClickStats(_ context.Context, linkID int64, since time.Time) ([]shortener.DailyClicks, []shortener.ReferrerClicks, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	days := map[string]int64{}
	refs := map[string]int64{}
	for _, c := range r.clicks {
		if c.LinkID != linkID || c.ClickedAt.Before(since) {
			continue
		}
		days[c.ClickedAt.UTC().Format(time.DateOnly)]++
		refs[referrerHost(c.Referrer)]++
	}

	daily := make([]shortener.DailyClicks, 0, len(days))
	for d, n := range days {
		daily = append(daily, shortener.DailyClicks{Date: d, Clicks: n})
	}
	sort.Slice(daily, func(i, j int) bool { return daily[i].Date < daily[j].Date })

	referrers := make([]shortener.ReferrerClicks, 0, len(refs))
	for ref, n := range refs {
		referrers = append(referrers, shortener.ReferrerClicks{Referrer: ref, Clicks: n})
	}
	sort.Slice(referrers, func(i, j int) bool {
		if referrers[i].Clicks != referrers[j].Clicks {
			return referrers[i].Clicks > referrers[j].Clicks
		}
		return referrers[i].Referrer < referrers[j].Referrer
	})
	if len(referrers) > 5 {
		referrers = referrers[:5]
	}
	return daily, referrers, nil
}

func (r *Repository) DeleteExpired(_ context.Context, before time.Time) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for code, link := range r.links {
		if link.ExpiresAt != nil && link.ExpiresAt.Before(before) {
			delete(r.links, code)
			n++
		}
	}
	return n, nil
}

// referrerHost mirrors the SQL used by the PostgreSQL repository.
func referrerHost(ref string) string {
	for _, prefix := range []string{"https://", "http://"} {
		if rest, ok := strings.CutPrefix(ref, prefix); ok {
			if i := strings.IndexAny(rest, "/:?#"); i >= 0 {
				rest = rest[:i]
			}
			if rest != "" {
				return rest
			}
		}
	}
	return "direct"
}

// Cache is an in-memory shortener.Cache that honours TTLs.
type Cache struct {
	mu      sync.Mutex
	entries map[string]cacheEntry
	Now     func() time.Time
	Gets    int // number of Get calls, for assertions
	Hits    int
}

type cacheEntry struct {
	link      shortener.Link
	expiresAt time.Time
}

// NewCache returns an empty cache.
func NewCache() *Cache {
	return &Cache{entries: map[string]cacheEntry{}, Now: time.Now}
}

func (c *Cache) Get(_ context.Context, code string) (*shortener.Link, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Gets++
	e, ok := c.entries[code]
	if !ok || !c.Now().Before(e.expiresAt) {
		return nil, shortener.ErrCacheMiss
	}
	c.Hits++
	link := e.link
	return &link, nil
}

func (c *Cache) Set(_ context.Context, link *shortener.Link, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[link.Code] = cacheEntry{link: *link, expiresAt: c.Now().Add(ttl)}
	return nil
}

func (c *Cache) Delete(_ context.Context, code string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, code)
	return nil
}

// TTL returns the remaining lifetime of a cached code (0 if absent).
func (c *Cache) TTL(code string) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[code]
	if !ok {
		return 0
	}
	return e.expiresAt.Sub(c.Now())
}
