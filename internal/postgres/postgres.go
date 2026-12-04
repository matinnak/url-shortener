// Package postgres implements shortener.Repository on PostgreSQL using pgx.
package postgres

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matinnak/url-shortener/internal/shortener"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

const uniqueViolation = "23505"

// Connect opens a connection pool and waits (up to `attempts` seconds) for
// the database to accept connections, which helps when starting with Docker.
func Connect(ctx context.Context, databaseURL string, attempts int) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	for i := 1; ; i++ {
		err = pool.Ping(ctx)
		if err == nil {
			return pool, nil
		}
		if i >= attempts {
			pool.Close()
			return nil, fmt.Errorf("ping database: %w", err)
		}
		select {
		case <-ctx.Done():
			pool.Close()
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// Migrate applies the embedded SQL migrations that have not run yet.
// Each file runs in its own transaction.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	rows, err := pool.Query(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("read applied migrations: %w", err)
	}
	applied := map[string]bool{}
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			rows.Close()
			return err
		}
		applied[version] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)

	for _, name := range names {
		version := name[len("migrations/"):]
		if applied[version] {
			continue
		}
		sql, err := migrationFiles.ReadFile(name)
		if err != nil {
			return err
		}
		if err := applyMigration(ctx, pool, version, string(sql)); err != nil {
			return fmt.Errorf("migration %s: %w", version, err)
		}
	}
	return nil
}

func applyMigration(ctx context.Context, pool *pgxpool.Pool, version, sql string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after a successful commit

	if _, err := tx.Exec(ctx, sql); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, version); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Repository implements shortener.Repository.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository returns a Repository backed by pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

var _ shortener.Repository = (*Repository)(nil)

const linkColumns = `id, code, original_url, is_custom, click_count, last_clicked_at, expires_at, created_at, updated_at`

func scanLink(row pgx.Row) (*shortener.Link, error) {
	var l shortener.Link
	err := row.Scan(&l.ID, &l.Code, &l.OriginalURL, &l.IsCustom, &l.ClickCount,
		&l.LastClickedAt, &l.ExpiresAt, &l.CreatedAt, &l.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, shortener.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// Create inserts a link and fills in its generated fields.
func (r *Repository) Create(ctx context.Context, link *shortener.Link) error {
	err := r.pool.QueryRow(ctx, `
		INSERT INTO links (code, original_url, is_custom, expires_at)
		VALUES ($1, $2, $3, $4)
		RETURNING id, click_count, created_at, updated_at`,
		link.Code, link.OriginalURL, link.IsCustom, link.ExpiresAt,
	).Scan(&link.ID, &link.ClickCount, &link.CreatedAt, &link.UpdatedAt)

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
		return shortener.ErrCodeTaken
	}
	return err
}

// GetByCode returns the link with the given code.
func (r *Repository) GetByCode(ctx context.Context, code string) (*shortener.Link, error) {
	return scanLink(r.pool.QueryRow(ctx, `SELECT `+linkColumns+` FROM links WHERE code = $1`, code))
}

// UpdateExpiration sets (or clears, when nil) a link's expiration.
func (r *Repository) UpdateExpiration(ctx context.Context, code string, expiresAt *time.Time) (*shortener.Link, error) {
	return scanLink(r.pool.QueryRow(ctx, `
		UPDATE links SET expires_at = $2, updated_at = NOW()
		WHERE code = $1
		RETURNING `+linkColumns, code, expiresAt))
}

// Delete removes a link; its clicks are removed by ON DELETE CASCADE.
func (r *Repository) Delete(ctx context.Context, code string) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM links WHERE code = $1`, code)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return shortener.ErrNotFound
	}
	return nil
}

// RecordClicks stores a batch of clicks and updates the per-link counters in
// a single statement (one round trip, atomic).
func (r *Repository) RecordClicks(ctx context.Context, clicks []shortener.Click) error {
	if len(clicks) == 0 {
		return nil
	}
	linkIDs := make([]int64, len(clicks))
	times := make([]time.Time, len(clicks))
	referrers := make([]string, len(clicks))
	agents := make([]string, len(clicks))
	for i, c := range clicks {
		linkIDs[i], times[i], referrers[i], agents[i] = c.LinkID, c.ClickedAt, c.Referrer, c.UserAgent
	}

	_, err := r.pool.Exec(ctx, `
		WITH inserted AS (
			INSERT INTO clicks (link_id, clicked_at, referrer, user_agent)
			SELECT c.link_id, c.clicked_at, NULLIF(c.referrer, ''), NULLIF(c.user_agent, '')
			FROM unnest($1::bigint[], $2::timestamptz[], $3::text[], $4::text[])
			     AS c(link_id, clicked_at, referrer, user_agent)
			JOIN links l ON l.id = c.link_id -- skip clicks for links deleted meanwhile
			RETURNING link_id, clicked_at
		)
		UPDATE links l
		SET click_count     = l.click_count + agg.clicks,
		    last_clicked_at = GREATEST(l.last_clicked_at, agg.last_clicked_at)
		FROM (
			SELECT link_id, COUNT(*) AS clicks, MAX(clicked_at) AS last_clicked_at
			FROM inserted
			GROUP BY link_id
		) agg
		WHERE l.id = agg.link_id`,
		linkIDs, times, referrers, agents)
	return err
}

// ClickStats returns clicks per UTC day and the top 5 referrer domains since `since`.
func (r *Repository) ClickStats(ctx context.Context, linkID int64, since time.Time) ([]shortener.DailyClicks, []shortener.ReferrerClicks, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT to_char(clicked_at AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day, COUNT(*) AS clicks
		FROM clicks
		WHERE link_id = $1 AND clicked_at >= $2
		GROUP BY day
		ORDER BY day`, linkID, since)
	if err != nil {
		return nil, nil, err
	}
	daily := []shortener.DailyClicks{}
	for rows.Next() {
		var d shortener.DailyClicks
		if err := rows.Scan(&d.Date, &d.Clicks); err != nil {
			rows.Close()
			return nil, nil, err
		}
		daily = append(daily, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = r.pool.Query(ctx, `
		SELECT COALESCE(substring(referrer FROM '^https?://([^/:?#]+)'), 'direct') AS source,
		       COUNT(*) AS clicks
		FROM clicks
		WHERE link_id = $1 AND clicked_at >= $2
		GROUP BY source
		ORDER BY clicks DESC, source
		LIMIT 5`, linkID, since)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	referrers := []shortener.ReferrerClicks{}
	for rows.Next() {
		var rc shortener.ReferrerClicks
		if err := rows.Scan(&rc.Referrer, &rc.Clicks); err != nil {
			return nil, nil, err
		}
		referrers = append(referrers, rc)
	}
	return daily, referrers, rows.Err()
}

// DeleteExpired removes links whose expiration is before `before`.
func (r *Repository) DeleteExpired(ctx context.Context, before time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM links WHERE expires_at IS NOT NULL AND expires_at < $1`, before)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
