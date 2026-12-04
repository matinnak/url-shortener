// Package httpapi exposes the shortener over HTTP (JSON API + redirects).
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/matinnak/url-shortener/internal/shortener"
)

// HealthCheck is one dependency reported by GET /healthz. When a critical
// check fails the endpoint answers 503; a failing non-critical check (Redis)
// only marks the service as degraded, because redirects still work without it.
type HealthCheck struct {
	Name     string
	Critical bool
	Check    func(ctx context.Context) error
}

// Server holds the HTTP handlers.
type Server struct {
	svc     *shortener.Service
	baseURL string
	checks  []HealthCheck
	log     *slog.Logger
	now     func() time.Time
}

// Config configures NewHandler.
type Config struct {
	Service      *shortener.Service
	BaseURL      string
	HealthChecks []HealthCheck
	Logger       *slog.Logger
	Now          func() time.Time
}

// NewHandler returns the complete HTTP handler with middleware applied.
func NewHandler(cfg Config) http.Handler {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &Server{svc: cfg.Service, baseURL: cfg.BaseURL, checks: cfg.HealthChecks, log: cfg.Logger, now: cfg.Now}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/links", s.createLink)
	mux.HandleFunc("GET /api/v1/links/{code}", s.getLink)
	mux.HandleFunc("PATCH /api/v1/links/{code}", s.updateLink)
	mux.HandleFunc("DELETE /api/v1/links/{code}", s.deleteLink)
	mux.HandleFunc("GET /api/v1/links/{code}/stats", s.linkStats)
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /{code}", s.redirect)
	mux.HandleFunc("/", s.notFound)

	var h http.Handler = mux
	h = recoverPanics(cfg.Logger)(h)
	h = logRequests(cfg.Logger)(h)
	h = requestID(h)
	return h
}

// --- response shapes ---

type linkResponse struct {
	Code          string     `json:"code"`
	ShortURL      string     `json:"short_url"`
	OriginalURL   string     `json:"original_url"`
	IsCustom      bool       `json:"is_custom"`
	ClickCount    int64      `json:"click_count"`
	LastClickedAt *time.Time `json:"last_clicked_at"`
	ExpiresAt     *time.Time `json:"expires_at"`
	IsExpired     bool       `json:"is_expired"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

func (s *Server) toResponse(l *shortener.Link) linkResponse {
	return linkResponse{
		Code:          l.Code,
		ShortURL:      s.baseURL + "/" + l.Code,
		OriginalURL:   l.OriginalURL,
		IsCustom:      l.IsCustom,
		ClickCount:    l.ClickCount,
		LastClickedAt: l.LastClickedAt,
		ExpiresAt:     l.ExpiresAt,
		IsExpired:     l.IsExpired(s.now()),
		CreatedAt:     l.CreatedAt,
		UpdatedAt:     l.UpdatedAt,
	}
}

// --- handlers ---

type createLinkRequest struct {
	URL         string `json:"url"`
	CustomAlias string `json:"custom_alias"`
	ExpiresIn   string `json:"expires_in"`
	ExpiresAt   string `json:"expires_at"`
}

// POST /api/v1/links
func (s *Server) createLink(w http.ResponseWriter, r *http.Request) {
	var req createLinkRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	link, err := s.svc.Create(r.Context(), shortener.CreateInput{
		URL:         req.URL,
		CustomAlias: req.CustomAlias,
		ExpiresIn:   req.ExpiresIn,
		ExpiresAt:   req.ExpiresAt,
	})
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/links/"+link.Code)
	writeData(w, http.StatusCreated, s.toResponse(link))
}

// GET /api/v1/links/{code}
func (s *Server) getLink(w http.ResponseWriter, r *http.Request) {
	link, err := s.svc.Get(r.Context(), r.PathValue("code"))
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeData(w, http.StatusOK, s.toResponse(link))
}

type updateLinkRequest struct {
	ExpiresIn string          `json:"expires_in"`
	ExpiresAt json.RawMessage `json:"expires_at"` // string, or null to remove the expiration
}

// PATCH /api/v1/links/{code}
func (s *Server) updateLink(w http.ResponseWriter, r *http.Request) {
	var req updateLinkRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	in := shortener.UpdateExpirationInput{ExpiresIn: req.ExpiresIn}
	if len(req.ExpiresAt) > 0 {
		if string(req.ExpiresAt) == "null" {
			in.RemoveExpiry = true
		} else if err := json.Unmarshal(req.ExpiresAt, &in.ExpiresAt); err != nil {
			s.writeServiceError(w, &shortener.ValidationError{Fields: []shortener.FieldError{
				{Field: "expires_at", Message: "must be an RFC 3339 timestamp string or null"},
			}})
			return
		}
	}
	link, err := s.svc.UpdateExpiration(r.Context(), r.PathValue("code"), in)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeData(w, http.StatusOK, s.toResponse(link))
}

// DELETE /api/v1/links/{code}
func (s *Server) deleteLink(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Delete(r.Context(), r.PathValue("code")); err != nil {
		s.writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type statsResponse struct {
	Code          string                     `json:"code"`
	ShortURL      string                     `json:"short_url"`
	TotalClicks   int64                      `json:"total_clicks"`
	LastClickedAt *time.Time                 `json:"last_clicked_at"`
	PeriodDays    int                        `json:"period_days"`
	PeriodClicks  int64                      `json:"period_clicks"`
	Daily         []shortener.DailyClicks    `json:"daily"`
	TopReferrers  []shortener.ReferrerClicks `json:"top_referrers"`
}

// GET /api/v1/links/{code}/stats?days=7
func (s *Server) linkStats(w http.ResponseWriter, r *http.Request) {
	days := 7
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			s.writeServiceError(w, &shortener.ValidationError{Fields: []shortener.FieldError{
				{Field: "days", Message: "must be an integer"},
			}})
			return
		}
		days = n
	}
	stats, err := s.svc.Stats(r.Context(), r.PathValue("code"), days)
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	writeData(w, http.StatusOK, statsResponse{
		Code:          stats.Link.Code,
		ShortURL:      s.baseURL + "/" + stats.Link.Code,
		TotalClicks:   stats.Link.ClickCount,
		LastClickedAt: stats.Link.LastClickedAt,
		PeriodDays:    stats.Days,
		PeriodClicks:  stats.PeriodClicks,
		Daily:         stats.Daily,
		TopReferrers:  stats.TopReferrers,
	})
}

// GET /{code} – the redirect itself.
func (s *Server) redirect(w http.ResponseWriter, r *http.Request) {
	target, err := s.svc.Resolve(r.Context(), r.PathValue("code"), shortener.ClickInfo{
		Referrer:  r.Referer(),
		UserAgent: r.UserAgent(),
	})
	if err != nil {
		s.writeServiceError(w, err)
		return
	}
	// 302 (not 301) and no-store so browsers come back every time and each click is counted.
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

// GET /healthz
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	status, code := "ok", http.StatusOK
	components := make(map[string]string, len(s.checks))
	for _, c := range s.checks {
		if err := c.Check(ctx); err != nil {
			components[c.Name] = "down"
			if c.Critical {
				status, code = "unavailable", http.StatusServiceUnavailable
			} else if status == "ok" {
				status = "degraded"
			}
			continue
		}
		components[c.Name] = "up"
	}
	writeJSON(w, code, map[string]any{"status": status, "components": components})
}

// GET /
func (s *Server) index(w http.ResponseWriter, _ *http.Request) {
	writeData(w, http.StatusOK, map[string]string{
		"service": "url-shortener",
		"docs":    "https://github.com/matinnak/url-shortener#api",
	})
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, "ROUTE_NOT_FOUND", "no route for "+r.Method+" "+r.URL.Path, nil)
}

// writeServiceError maps domain errors to HTTP responses.
func (s *Server) writeServiceError(w http.ResponseWriter, err error) {
	var verr *shortener.ValidationError
	switch {
	case errors.As(err, &verr):
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "validation failed", verr.Fields)
	case errors.Is(err, shortener.ErrNotFound):
		writeError(w, http.StatusNotFound, "LINK_NOT_FOUND", "short link not found", nil)
	case errors.Is(err, shortener.ErrExpired):
		writeError(w, http.StatusGone, "LINK_EXPIRED", "this short link has expired", nil)
	case errors.Is(err, shortener.ErrCodeTaken):
		writeError(w, http.StatusConflict, "ALIAS_TAKEN", "this custom alias is already in use",
			[]shortener.FieldError{{Field: "custom_alias", Message: "is already in use"}})
	default:
		s.log.Error("request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "an unexpected error occurred", nil)
	}
}
