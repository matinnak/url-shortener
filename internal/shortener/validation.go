package shortener

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxURLLength is the longest original URL that can be shortened.
	MaxURLLength = 2048
	// MaxExpiration is the furthest in the future a link may expire.
	MaxExpiration = 5 * 365 * 24 * time.Hour
)

// FieldError describes one invalid input field.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// ValidationError collects every invalid field of a request.
type ValidationError struct {
	Fields []FieldError
}

func (e *ValidationError) Error() string {
	parts := make([]string, len(e.Fields))
	for i, f := range e.Fields {
		parts[i] = f.Field + " " + f.Message
	}
	return "validation failed: " + strings.Join(parts, "; ")
}

func (e *ValidationError) add(field, message string) {
	e.Fields = append(e.Fields, FieldError{Field: field, Message: message})
}

func (e *ValidationError) orNil() error {
	if len(e.Fields) == 0 {
		return nil
	}
	return e
}

var (
	aliasPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{3,32}$`)
	codePattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

	// Paths used by the service itself can never be aliases.
	reservedAliases = map[string]bool{
		"api": true, "healthz": true, "health": true, "metrics": true,
		"admin": true, "static": true, "assets": true, "favicon": true,
	}
)

// normalizeURL checks that raw is a public http(s) URL and returns it in
// normalized form. blockedHosts (e.g. the shortener's own host) are rejected
// to prevent redirect loops.
func normalizeURL(raw string, blockedHosts []string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("is required")
	}
	if len(raw) > MaxURLLength {
		return "", fmt.Errorf("must be at most %d characters", MaxURLLength)
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("is not a valid URL")
	}

	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("must start with http:// or https://")
	}
	if u.User != nil {
		return "", fmt.Errorf("must not contain credentials")
	}

	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("must include a host")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("has an invalid port")
		}
	}

	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
			addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalMulticast() {
			return "", fmt.Errorf("must not point to a private or local address")
		}
	} else {
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
			return "", fmt.Errorf("must not point to a private or local address")
		}
		if !strings.Contains(strings.Trim(host, "."), ".") {
			return "", fmt.Errorf("must use a fully qualified domain name")
		}
	}

	for _, blocked := range blockedHosts {
		if host == strings.ToLower(blocked) {
			return "", fmt.Errorf("must not point to this URL shortener")
		}
	}

	u.Host = strings.ToLower(u.Host)
	return u.String(), nil
}

// validateAlias checks a custom alias chosen by the client.
func validateAlias(alias string) error {
	if !aliasPattern.MatchString(alias) {
		return fmt.Errorf("must be 3-32 characters: letters, digits, '-' or '_'")
	}
	if reservedAliases[strings.ToLower(alias)] {
		return fmt.Errorf("is reserved")
	}
	return nil
}

// isValidCode is a cheap check run before any cache or database lookup.
func isValidCode(code string) bool {
	return codePattern.MatchString(code)
}

// parseExpiresIn parses a relative duration such as "30m", "24h" or "7d".
func parseExpiresIn(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	var d time.Duration
	if days, ok := strings.CutSuffix(raw, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil {
			return 0, fmt.Errorf("must be a duration such as 30m, 24h or 7d")
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(raw); err != nil {
			return 0, fmt.Errorf("must be a duration such as 30m, 24h or 7d")
		}
	}
	if d < time.Minute {
		return 0, fmt.Errorf("must be at least 1m")
	}
	if d > MaxExpiration {
		return 0, fmt.Errorf("must be at most %dd", int(MaxExpiration.Hours()/24))
	}
	return d, nil
}

// resolveExpiration turns expires_in / expires_at input into an absolute time.
// Both empty means "never expires". Errors are added to verr.
func resolveExpiration(expiresIn, expiresAt string, now time.Time, verr *ValidationError) *time.Time {
	switch {
	case expiresIn != "" && expiresAt != "":
		verr.add("expires_at", "cannot be combined with expires_in")
		return nil
	case expiresIn != "":
		d, err := parseExpiresIn(expiresIn)
		if err != nil {
			verr.add("expires_in", err.Error())
			return nil
		}
		t := now.Add(d).UTC().Truncate(time.Second)
		return &t
	case expiresAt != "":
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(expiresAt))
		if err != nil {
			verr.add("expires_at", "must be an RFC 3339 timestamp such as 2027-01-31T23:59:59Z")
			return nil
		}
		if !t.After(now) {
			verr.add("expires_at", "must be in the future")
			return nil
		}
		if t.Sub(now) > MaxExpiration {
			verr.add("expires_at", fmt.Sprintf("must be within %d days", int(MaxExpiration.Hours()/24)))
			return nil
		}
		t = t.UTC()
		return &t
	default:
		return nil
	}
}
