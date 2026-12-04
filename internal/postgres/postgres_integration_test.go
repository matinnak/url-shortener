//go:build integration

package postgres_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matinnak/url-shortener/internal/postgres"
	"github.com/matinnak/url-shortener/internal/shortener"
)

// Run with: TEST_DATABASE_URL=postgres://... go test -tags integration ./...
func setup(t *testing.T) (*postgres.Repository, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := postgres.Connect(ctx, url, 5)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	// Running migrations twice must be a no-op.
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE links, clicks RESTART IDENTITY CASCADE`); err != nil {
		t.Fatal(err)
	}
	return postgres.NewRepository(pool), pool
}

func TestRepositoryLifecycle(t *testing.T) {
	repo, _ := setup(t)
	ctx := context.Background()

	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	link := &shortener.Link{Code: "abc1234", OriginalURL: "https://example.com", ExpiresAt: &expires}
	if err := repo.Create(ctx, link); err != nil {
		t.Fatal(err)
	}
	if link.ID == 0 || link.CreatedAt.IsZero() {
		t.Fatalf("generated fields not set: %+v", link)
	}

	dup := &shortener.Link{Code: "abc1234", OriginalURL: "https://other.com"}
	if err := repo.Create(ctx, dup); !errors.Is(err, shortener.ErrCodeTaken) {
		t.Fatalf("err = %v, want ErrCodeTaken", err)
	}

	got, err := repo.GetByCode(ctx, "abc1234")
	if err != nil {
		t.Fatal(err)
	}
	if got.OriginalURL != "https://example.com" || got.ExpiresAt == nil || !got.ExpiresAt.Equal(expires) || got.LastClickedAt != nil {
		t.Fatalf("unexpected link %+v", got)
	}
	if _, err := repo.GetByCode(ctx, "missing"); !errors.Is(err, shortener.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}

	updated, err := repo.UpdateExpiration(ctx, "abc1234", nil)
	if err != nil || updated.ExpiresAt != nil {
		t.Fatalf("clear expiration: %+v, %v", updated, err)
	}
	if _, err := repo.UpdateExpiration(ctx, "missing", nil); !errors.Is(err, shortener.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}

	if err := repo.Delete(ctx, "abc1234"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Delete(ctx, "abc1234"); !errors.Is(err, shortener.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestRecordClicksAndStats(t *testing.T) {
	repo, _ := setup(t)
	ctx := context.Background()

	a := &shortener.Link{Code: "linkA", OriginalURL: "https://a.com"}
	b := &shortener.Link{Code: "linkB", OriginalURL: "https://b.com"}
	for _, l := range []*shortener.Link{a, b} {
		if err := repo.Create(ctx, l); err != nil {
			t.Fatal(err)
		}
	}

	day := time.Date(2026, 5, 20, 10, 0, 0, 0, time.UTC)
	err := repo.RecordClicks(ctx, []shortener.Click{
		{LinkID: a.ID, ClickedAt: day, Referrer: "https://news.ycombinator.com/item?id=1", UserAgent: "UA"},
		{LinkID: a.ID, ClickedAt: day.Add(time.Hour), Referrer: "https://news.ycombinator.com/", UserAgent: `quote " and \ backslash`},
		{LinkID: a.ID, ClickedAt: day.AddDate(0, 0, 1)},
		{LinkID: b.ID, ClickedAt: day},
		{LinkID: 999999, ClickedAt: day}, // unknown link: ignored, not an error
	})
	if err != nil {
		t.Fatal(err)
	}

	gotA, _ := repo.GetByCode(ctx, "linkA")
	if gotA.ClickCount != 3 || gotA.LastClickedAt == nil || !gotA.LastClickedAt.Equal(day.AddDate(0, 0, 1)) {
		t.Fatalf("link A counters: %+v", gotA)
	}
	gotB, _ := repo.GetByCode(ctx, "linkB")
	if gotB.ClickCount != 1 {
		t.Fatalf("link B click_count = %d", gotB.ClickCount)
	}

	daily, refs, err := repo.ClickStats(ctx, a.ID, day.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(daily) != 2 || daily[0] != (shortener.DailyClicks{Date: "2026-05-20", Clicks: 2}) || daily[1] != (shortener.DailyClicks{Date: "2026-05-21", Clicks: 1}) {
		t.Fatalf("daily = %+v", daily)
	}
	if len(refs) != 2 || refs[0] != (shortener.ReferrerClicks{Referrer: "news.ycombinator.com", Clicks: 2}) || refs[1].Referrer != "direct" {
		t.Fatalf("referrers = %+v", refs)
	}
}

func TestDeleteExpired(t *testing.T) {
	repo, pool := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()

	past := now.Add(-48 * time.Hour)
	future := now.Add(48 * time.Hour)
	for code, exp := range map[string]*time.Time{"old": &past, "new": &future, "never": nil} {
		if err := repo.Create(ctx, &shortener.Link{Code: code, OriginalURL: "https://x.com", ExpiresAt: exp}); err != nil {
			t.Fatal(err)
		}
	}
	old, _ := repo.GetByCode(ctx, "old")
	_ = repo.RecordClicks(ctx, []shortener.Click{{LinkID: old.ID, ClickedAt: now}})

	n, err := repo.DeleteExpired(ctx, now.Add(-24*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("deleted %d, %v; want 1", n, err)
	}
	var clicks int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM clicks`).Scan(&clicks); err != nil || clicks != 0 {
		t.Fatalf("clicks of purged links should cascade, got %d (%v)", clicks, err)
	}
}
