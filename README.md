# URL Shortener Service

![CI](https://github.com/matinnak/url-shortener/actions/workflows/ci.yml/badge.svg)
![Go](https://img.shields.io/badge/Go-1.24-00ADD8?logo=go&logoColor=white)
![PostgreSQL](https://img.shields.io/badge/PostgreSQL-16-4169E1?logo=postgresql&logoColor=white)
![Redis](https://img.shields.io/badge/Redis-7-DC382D?logo=redis&logoColor=white)
![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)

A URL shortening service written in Go. It generates unique short links, redirects visitors to the original URLs, tracks every click, validates URLs, manages link expiration, stores data in **PostgreSQL**, and uses **Redis** to cache hot links.

## Features

- **Unique short links**: 7-character base62 codes from `crypto/rand` (62⁷ ≈ 3.5 trillion combinations) with retry on collision, or a **custom alias** (`/summer-sale`)
- **Fast redirects**: cache-aside lookups in Redis with PostgreSQL as the source of truth, so cached redirects are served in under a millisecond
- **Click tracking**: every redirect is recorded with timestamp, referrer and user agent. Clicks are queued in memory and written **asynchronously in batches** (one SQL statement per batch), so redirects never wait on the database
- **Analytics**: total clicks, last click, clicks per day (zero-filled) and top referrer domains
- **URL validation**: http/https only, max 2048 chars, no embedded credentials, no private, loopback or link-local addresses (basic SSRF/abuse protection), no links back to the shortener itself (redirect loops)
- **Expiration management**: links can expire after a duration (`"24h"`, `"7d"`) or at an exact time; expiration can be extended, changed or removed later. Expired links answer **410 Gone**, and a background job purges them after a retention period
- **Resilience**: if Redis is down, redirects fall back to PostgreSQL and `/healthz` reports `degraded` instead of failing
- **Production details**: structured JSON logs (`log/slog`), request IDs, panic recovery, server timeouts, graceful shutdown that flushes queued clicks, embedded SQL migrations
- **Tests**: unit and HTTP tests with in-memory fakes, plus integration tests against real PostgreSQL and Redis in GitHub Actions

## Architecture

```mermaid
flowchart LR
    Client -->|GET /code| API[Go HTTP server]
    API -->|1. lookup| Redis[(Redis cache)]
    API -->|2. on miss| PG[(PostgreSQL)]
    API -->|3. enqueue click| Q[[Click queue]]
    Q -->|batched insert| PG
    API -->|302 Found| Client
    Cleanup[Cleanup job] -->|purge expired| PG
```

```
cmd/server/            entry point: config, wiring, graceful shutdown
internal/
├── shortener/         domain logic: service, validation, code generation, click recorder
├── postgres/          Repository on pgx + embedded SQL migrations
├── cache/             Redis cache on go-redis
├── httpapi/           HTTP handlers, JSON responses, middleware
├── config/            environment configuration
└── memory/            in-memory Repository and Cache used by the tests
```

The domain package defines small interfaces (`Repository`, `Cache`, `ClickTracker`) and has no dependency on PostgreSQL, Redis or HTTP, so the business rules are tested in isolation.

## Getting started

### With Docker Compose (recommended)

```bash
git clone https://github.com/matinnak/url-shortener.git
cd url-shortener
docker compose up --build
```

The service starts on `http://localhost:8080` together with PostgreSQL and Redis. Migrations run automatically.

### Locally

Requirements: Go 1.24+, PostgreSQL and Redis.

```bash
go mod tidy                       # download dependencies
createdb url_shortener
cp .env.example .env              # adjust if needed
set -a && source .env && set +a   # export the variables
go run ./cmd/server
```

### Try it

```bash
# Shorten a URL that expires in 7 days
curl -s -X POST localhost:8080/api/v1/links \
  -H 'Content-Type: application/json' \
  -d '{"url": "https://go.dev/doc/effective_go", "custom_alias": "effective-go", "expires_in": "7d"}'

# Follow it
curl -i localhost:8080/effective-go

# See the analytics
curl -s 'localhost:8080/api/v1/links/effective-go/stats?days=7'
```

## API

All JSON responses use one envelope: `{"data": ...}` on success and `{"error": {"code", "message", "details"}}` on failure.

| Method | Path | Description |
| --- | --- | --- |
| `POST` | `/api/v1/links` | Create a short link |
| `GET` | `/api/v1/links/{code}` | Link details including click count |
| `PATCH` | `/api/v1/links/{code}` | Change or remove the expiration |
| `DELETE` | `/api/v1/links/{code}` | Delete a link and its clicks |
| `GET` | `/api/v1/links/{code}/stats?days=7` | Click analytics (1–365 days) |
| `GET` | `/{code}` | Redirect (`302`) to the original URL |
| `GET` | `/healthz` | Status of PostgreSQL and Redis |

### Create a link

`POST /api/v1/links`

| Field | Required | Description |
| --- | --- | --- |
| `url` | yes | `http`/`https` URL, max 2048 characters |
| `custom_alias` | no | 3–32 characters: letters, digits, `-`, `_` |
| `expires_in` | no | Duration such as `30m`, `24h` or `7d` (max 5 years) |
| `expires_at` | no | RFC 3339 timestamp; cannot be combined with `expires_in` |

```json
201 Created
Location: /api/v1/links/effective-go

{
  "data": {
    "code": "effective-go",
    "short_url": "http://localhost:8080/effective-go",
    "original_url": "https://go.dev/doc/effective_go",
    "is_custom": true,
    "click_count": 0,
    "last_clicked_at": null,
    "expires_at": "2026-12-12T20:39:35Z",
    "is_expired": false,
    "created_at": "2026-12-05T20:39:35.092216Z",
    "updated_at": "2026-12-05T20:39:35.092216Z"
  }
}
```

Every invalid field is reported at once:

```json
400 Bad Request

{
  "error": {
    "code": "VALIDATION_ERROR",
    "message": "validation failed",
    "details": [
      { "field": "url", "message": "must not point to a private or local address" },
      { "field": "custom_alias", "message": "is reserved" }
    ]
  }
}
```

### Manage expiration

`PATCH /api/v1/links/{code}` with exactly one of:

```json
{ "expires_in": "30d" }
{ "expires_at": "2027-06-30T23:59:59Z" }
{ "expires_at": null }
```

The last one removes the expiration. Extending an expired link that has not been purged yet makes it work again.

### Stats

```json
GET /api/v1/links/effective-go/stats?days=3

{
  "data": {
    "code": "effective-go",
    "short_url": "http://localhost:8080/effective-go",
    "total_clicks": 3,
    "last_clicked_at": "2026-12-05T20:39:35.11227Z",
    "period_days": 3,
    "period_clicks": 3,
    "daily": [
      { "date": "2026-12-03", "clicks": 0 },
      { "date": "2026-12-04", "clicks": 0 },
      { "date": "2026-12-05", "clicks": 3 }
    ],
    "top_referrers": [{ "referrer": "news.ycombinator.com", "clicks": 3 }]
  }
}
```

### Status codes

| Status | Meaning |
| --- | --- |
| `201` | Link created |
| `302` | Redirect to the original URL |
| `204` | Link deleted |
| `400` | Validation error or malformed JSON |
| `404` | Unknown short code or route |
| `409` | Custom alias already taken |
| `410` | Link expired |
| `413` / `415` | Body too large / not JSON |
| `503` | PostgreSQL unreachable (`/healthz`) |

## Configuration

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8080` | HTTP port |
| `BASE_URL` | `http://localhost:$PORT` | Public base of the short links |
| `DATABASE_URL` | `postgres://postgres:postgres@localhost:5432/url_shortener?sslmode=disable` | PostgreSQL connection |
| `REDIS_URL` | `redis://localhost:6379/0` | Redis connection |
| `CODE_LENGTH` | `7` | Length of generated codes (4–16) |
| `CACHE_TTL` | `24h` | Max time a link stays in Redis |
| `CLEANUP_INTERVAL` | `1h` | How often expired links are purged |
| `EXPIRED_RETENTION` | `168h` | How long expired links answer `410` before being deleted |
| `SHUTDOWN_TIMEOUT` | `15s` | Grace period for in-flight requests and queued clicks |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |

## Design notes

- **302 instead of 301.** Browsers cache permanent redirects and would skip the service on later visits, so clicks would be lost. Responses also send `Cache-Control: no-store`.
- **Cache-aside with a bounded TTL.** On a cache miss the link is loaded from PostgreSQL and cached for `min(CACHE_TTL, time until expiry)`, so a cached link can never outlive its expiration. Updates and deletes invalidate the key.
- **Asynchronous, batched click writes.** Redirects push clicks into a buffered channel. A single writer flushes up to 100 clicks (or every second) with one `INSERT … SELECT unnest(...)` that also increments the per-link counters, using a data-modifying CTE. If the buffer is full, clicks are dropped and counted rather than slowing down redirects. Remaining clicks are flushed on shutdown.
- **Collision handling.** Uniqueness is enforced by a `UNIQUE` constraint; on a `23505` error the service retries with a new random code.
- **Expiration lifecycle.** Active → expired (`410 Gone`, still editable) → purged after `EXPIRED_RETENTION` (`404`). Clicks are deleted with their link via `ON DELETE CASCADE`.

## Testing

```bash
make test               # unit + HTTP tests, no services needed
make test-integration   # also runs PostgreSQL and Redis tests (needs both running)
```

CI runs `go vet`, the race detector, and the integration tests against PostgreSQL 16 and Redis 7 service containers.

## License

[MIT](LICENSE)
