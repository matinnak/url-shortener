package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/matinnak/url-shortener/internal/httpapi"
	"github.com/matinnak/url-shortener/internal/memory"
	"github.com/matinnak/url-shortener/internal/shortener"
)

const baseURL = "https://sho.rt"

type testClicks struct{ n int }

func (c *testClicks) Track(shortener.Click) { c.n++ }

type env struct {
	handler http.Handler
	repo    *memory.Repository
	clicks  *testClicks
	now     *time.Time
}

func newEnv(t *testing.T, checks ...httpapi.HealthCheck) *env {
	t.Helper()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	repo := memory.NewRepository()
	repo.Now = clock
	cache := memory.NewCache()
	cache.Now = clock
	clicks := &testClicks{}
	svc := shortener.NewService(repo, cache, clicks, shortener.Options{
		BlockedHosts: []string{"sho.rt"}, Logger: logger, Now: clock,
	})
	h := httpapi.NewHandler(httpapi.Config{Service: svc, BaseURL: baseURL, Logger: logger, Now: clock, HealthChecks: checks})
	return &env{handler: h, repo: repo, clicks: clicks, now: &now}
}

type response struct {
	Status int
	Header http.Header
	Body   map[string]any
}

func (e *env) do(t *testing.T, method, path, body string, headers ...string) response {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)

	res := response{Status: rec.Code, Header: rec.Header()}
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(rec.Body.Bytes(), &res.Body); err != nil {
			t.Fatalf("invalid JSON %q: %v", rec.Body.String(), err)
		}
	}
	return res
}

func data(r response) map[string]any { return r.Body["data"].(map[string]any) }
func errCode(r response) string {
	return r.Body["error"].(map[string]any)["code"].(string)
}

func (e *env) create(t *testing.T, body string) map[string]any {
	t.Helper()
	res := e.do(t, http.MethodPost, "/api/v1/links", body)
	if res.Status != http.StatusCreated {
		t.Fatalf("create: status %d, body %v", res.Status, res.Body)
	}
	return data(res)
}

func TestCreateLink(t *testing.T) {
	e := newEnv(t)
	res := e.do(t, http.MethodPost, "/api/v1/links", `{"url": "https://example.com/very/long/path?x=1"}`)

	if res.Status != http.StatusCreated {
		t.Fatalf("status = %d, body = %v", res.Status, res.Body)
	}
	d := data(res)
	code := d["code"].(string)
	if len(code) != 7 {
		t.Fatalf("code = %q", code)
	}
	if d["short_url"] != baseURL+"/"+code || d["original_url"] != "https://example.com/very/long/path?x=1" {
		t.Fatalf("unexpected body %v", d)
	}
	if d["expires_at"] != nil || d["is_expired"] != false || d["click_count"].(float64) != 0 {
		t.Fatalf("unexpected body %v", d)
	}
	if res.Header.Get("Location") != "/api/v1/links/"+code {
		t.Fatalf("Location = %q", res.Header.Get("Location"))
	}
	if res.Header.Get("X-Request-ID") == "" {
		t.Fatal("missing X-Request-ID")
	}
}

func TestCreateLinkWithAliasAndExpiration(t *testing.T) {
	e := newEnv(t)
	d := e.create(t, `{"url": "https://example.com", "custom_alias": "summer-sale", "expires_in": "7d"}`)
	if d["code"] != "summer-sale" || d["is_custom"] != true || d["expires_at"] != "2026-06-08T12:00:00Z" {
		t.Fatalf("unexpected body %v", d)
	}

	res := e.do(t, http.MethodPost, "/api/v1/links", `{"url": "https://other.com", "custom_alias": "summer-sale"}`)
	if res.Status != http.StatusConflict || errCode(res) != "ALIAS_TAKEN" {
		t.Fatalf("status = %d, body = %v", res.Status, res.Body)
	}
}

func TestCreateLinkValidation(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		name, body, contentType string
		status                  int
		code                    string
	}{
		{"invalid fields", `{"url": "javascript:alert(1)", "custom_alias": "x", "expires_in": "soon"}`, "application/json", 400, "VALIDATION_ERROR"},
		{"self link", `{"url": "https://sho.rt/abc"}`, "application/json", 400, "VALIDATION_ERROR"},
		{"unknown field", `{"url": "https://example.com", "owner": "me"}`, "application/json", 400, "VALIDATION_ERROR"},
		{"wrong type", `{"url": 42}`, "application/json", 400, "VALIDATION_ERROR"},
		{"malformed", `{"url": `, "application/json", 400, "INVALID_JSON"},
		{"two objects", `{"url": "https://a.com"} {}`, "application/json", 400, "INVALID_JSON"},
		{"empty", ``, "application/json", 400, "INVALID_JSON"},
		{"not json", `url=https://example.com`, "application/x-www-form-urlencoded", 415, "UNSUPPORTED_MEDIA_TYPE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := e.do(t, http.MethodPost, "/api/v1/links", tc.body, "Content-Type", tc.contentType)
			if res.Status != tc.status || errCode(res) != tc.code {
				t.Fatalf("status = %d, body = %v; want %d %s", res.Status, res.Body, tc.status, tc.code)
			}
		})
	}

	res := e.do(t, http.MethodPost, "/api/v1/links", `{"url": "ftp://x", "custom_alias": "x"}`)
	details := res.Body["error"].(map[string]any)["details"].([]any)
	if len(details) != 2 {
		t.Fatalf("expected one detail per invalid field, got %v", details)
	}
}

func TestRedirect(t *testing.T) {
	e := newEnv(t)
	code := e.create(t, `{"url": "https://example.com/target"}`)["code"].(string)

	res := e.do(t, http.MethodGet, "/"+code, "", "Referer", "https://twitter.com/post")
	if res.Status != http.StatusFound {
		t.Fatalf("status = %d", res.Status)
	}
	if res.Header.Get("Location") != "https://example.com/target" {
		t.Fatalf("Location = %q", res.Header.Get("Location"))
	}
	if res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", res.Header.Get("Cache-Control"))
	}
	if e.clicks.n != 1 {
		t.Fatalf("clicks tracked = %d, want 1", e.clicks.n)
	}
}

func TestRedirectErrors(t *testing.T) {
	e := newEnv(t)
	code := e.create(t, `{"url": "https://example.com", "expires_in": "1h"}`)["code"].(string)

	*e.now = e.now.Add(2 * time.Hour)
	res := e.do(t, http.MethodGet, "/"+code, "")
	if res.Status != http.StatusGone || errCode(res) != "LINK_EXPIRED" {
		t.Fatalf("expired: status = %d, body = %v", res.Status, res.Body)
	}

	res = e.do(t, http.MethodGet, "/doesNotExist", "")
	if res.Status != http.StatusNotFound || errCode(res) != "LINK_NOT_FOUND" {
		t.Fatalf("missing: status = %d, body = %v", res.Status, res.Body)
	}
}

func TestGetUpdateDeleteLink(t *testing.T) {
	e := newEnv(t)
	code := e.create(t, `{"url": "https://example.com", "custom_alias": "docs"}`)["code"].(string)

	if res := e.do(t, http.MethodGet, "/api/v1/links/"+code, ""); res.Status != 200 || data(res)["code"] != "docs" {
		t.Fatalf("get: %d %v", res.Status, res.Body)
	}

	res := e.do(t, http.MethodPatch, "/api/v1/links/"+code, `{"expires_at": "2026-12-31T23:59:59Z"}`)
	if res.Status != 200 || data(res)["expires_at"] != "2026-12-31T23:59:59Z" {
		t.Fatalf("set expiry: %d %v", res.Status, res.Body)
	}
	res = e.do(t, http.MethodPatch, "/api/v1/links/"+code, `{"expires_at": null}`)
	if res.Status != 200 || data(res)["expires_at"] != nil {
		t.Fatalf("remove expiry: %d %v", res.Status, res.Body)
	}
	res = e.do(t, http.MethodPatch, "/api/v1/links/"+code, `{"expires_at": 5}`)
	if res.Status != 400 {
		t.Fatalf("bad expiry: %d %v", res.Status, res.Body)
	}
	res = e.do(t, http.MethodPatch, "/api/v1/links/"+code, `{}`)
	if res.Status != 400 {
		t.Fatalf("empty patch: %d %v", res.Status, res.Body)
	}

	if res := e.do(t, http.MethodDelete, "/api/v1/links/"+code, ""); res.Status != http.StatusNoContent {
		t.Fatalf("delete: %d", res.Status)
	}
	if res := e.do(t, http.MethodGet, "/api/v1/links/"+code, ""); res.Status != 404 {
		t.Fatalf("get after delete: %d", res.Status)
	}
	if res := e.do(t, http.MethodDelete, "/api/v1/links/"+code, ""); res.Status != 404 {
		t.Fatalf("second delete: %d", res.Status)
	}
}

func TestStats(t *testing.T) {
	e := newEnv(t)
	d := e.create(t, `{"url": "https://example.com"}`)
	code := d["code"].(string)
	link, _ := e.repo.GetByCode(context.Background(), code)
	_ = e.repo.RecordClicks(context.Background(), []shortener.Click{
		{LinkID: link.ID, ClickedAt: *e.now, Referrer: "https://github.com/x"},
		{LinkID: link.ID, ClickedAt: *e.now},
	})

	res := e.do(t, http.MethodGet, "/api/v1/links/"+code+"/stats?days=3", "")
	if res.Status != 200 {
		t.Fatalf("status = %d, body = %v", res.Status, res.Body)
	}
	s := data(res)
	if s["total_clicks"].(float64) != 2 || s["period_days"].(float64) != 3 || len(s["daily"].([]any)) != 3 {
		t.Fatalf("unexpected stats %v", s)
	}
	if len(s["top_referrers"].([]any)) != 2 {
		t.Fatalf("top_referrers = %v", s["top_referrers"])
	}

	for _, q := range []string{"?days=abc", "?days=0", "?days=1000"} {
		if res := e.do(t, http.MethodGet, "/api/v1/links/"+code+"/stats"+q, ""); res.Status != 400 {
			t.Fatalf("%s: status = %d", q, res.Status)
		}
	}
}

func TestHealth(t *testing.T) {
	ok := func(context.Context) error { return nil }
	down := func(context.Context) error { return errors.New("down") }

	cases := []struct {
		name          string
		pg, redis     func(context.Context) error
		status        int
		overallStatus string
	}{
		{"all up", ok, ok, 200, "ok"},
		{"redis down", ok, down, 200, "degraded"},
		{"postgres down", down, ok, 503, "unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t,
				httpapi.HealthCheck{Name: "postgres", Critical: true, Check: tc.pg},
				httpapi.HealthCheck{Name: "redis", Check: tc.redis},
			)
			res := e.do(t, http.MethodGet, "/healthz", "")
			if res.Status != tc.status || res.Body["status"] != tc.overallStatus {
				t.Fatalf("status = %d, body = %v", res.Status, res.Body)
			}
		})
	}
}

func TestUnknownRoutes(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/a/b/c"},
		{http.MethodPost, "/abc"},
		{http.MethodPut, "/api/v1/links/abc"},
	} {
		res := e.do(t, tc.method, tc.path, "")
		if res.Status != 404 || errCode(res) != "ROUTE_NOT_FOUND" {
			t.Fatalf("%s %s: status = %d, body = %v", tc.method, tc.path, res.Status, res.Body)
		}
	}
	if res := e.do(t, http.MethodGet, "/", ""); res.Status != 200 {
		t.Fatalf("index: %d", res.Status)
	}
}
