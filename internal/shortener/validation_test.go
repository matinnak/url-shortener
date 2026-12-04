package shortener

import (
	"strings"
	"testing"
	"time"
)

func TestNormalizeURL(t *testing.T) {
	blocked := []string{"sho.rt"}
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr string
	}{
		{name: "https", in: "https://example.com/a?b=1#c", want: "https://example.com/a?b=1#c"},
		{name: "trims and lowercases scheme and host", in: "  HTTP://Example.COM/Path  ", want: "http://example.com/Path"},
		{name: "keeps port", in: "https://example.com:8443/x", want: "https://example.com:8443/x"},
		{name: "public IP", in: "http://8.8.8.8/dns", want: "http://8.8.8.8/dns"},
		{name: "empty", in: "   ", wantErr: "is required"},
		{name: "too long", in: "https://example.com/" + strings.Repeat("a", MaxURLLength), wantErr: "at most"},
		{name: "no scheme", in: "example.com/page", wantErr: "http:// or https://"},
		{name: "ftp", in: "ftp://example.com/file", wantErr: "http:// or https://"},
		{name: "javascript", in: "javascript:alert(1)", wantErr: "http:// or https://"},
		{name: "credentials", in: "https://user:pass@example.com", wantErr: "credentials"},
		{name: "missing host", in: "https:///path", wantErr: "host"},
		{name: "localhost", in: "http://localhost:3000", wantErr: "private or local"},
		{name: "loopback IP", in: "http://127.0.0.1/admin", wantErr: "private or local"},
		{name: "private IP", in: "http://192.168.1.1", wantErr: "private or local"},
		{name: "IPv6 loopback", in: "http://[::1]/", wantErr: "private or local"},
		{name: "single label host", in: "http://intranet/wiki", wantErr: "fully qualified"},
		{name: "bad port", in: "http://example.com:99999", wantErr: "port"},
		{name: "self reference", in: "https://SHO.RT/abc", wantErr: "this URL shortener"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeURL(tt.in, blocked)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("normalizeURL(%q) error = %v, want containing %q", tt.in, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizeURL(%q) unexpected error: %v", tt.in, err)
			}
			if got != tt.want {
				t.Fatalf("normalizeURL(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestValidateAlias(t *testing.T) {
	valid := []string{"abc", "my-link", "Promo_2026", strings.Repeat("a", 32)}
	invalid := []string{"ab", strings.Repeat("a", 33), "has space", "dot.ted", "emoji🙂", "api", "HEALTHZ"}
	for _, a := range valid {
		if err := validateAlias(a); err != nil {
			t.Errorf("validateAlias(%q) = %v, want nil", a, err)
		}
	}
	for _, a := range invalid {
		if err := validateAlias(a); err == nil {
			t.Errorf("validateAlias(%q) = nil, want error", a)
		}
	}
}

func TestParseExpiresIn(t *testing.T) {
	ok := map[string]time.Duration{"30m": 30 * time.Minute, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "1h30m": 90 * time.Minute}
	for in, want := range ok {
		got, err := parseExpiresIn(in)
		if err != nil || got != want {
			t.Errorf("parseExpiresIn(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "soon", "10s", "-1h", "0d", "4000d", "1.5d"} {
		if _, err := parseExpiresIn(in); err == nil {
			t.Errorf("parseExpiresIn(%q) = nil error, want error", in)
		}
	}
}

func TestResolveExpiration(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("none", func(t *testing.T) {
		verr := &ValidationError{}
		if got := resolveExpiration("", "", now, verr); got != nil || verr.orNil() != nil {
			t.Fatalf("got %v, %v", got, verr.orNil())
		}
	})
	t.Run("relative", func(t *testing.T) {
		verr := &ValidationError{}
		got := resolveExpiration("2d", "", now, verr)
		if got == nil || !got.Equal(now.Add(48*time.Hour)) {
			t.Fatalf("got %v", got)
		}
	})
	t.Run("absolute", func(t *testing.T) {
		verr := &ValidationError{}
		got := resolveExpiration("", "2026-02-01T00:00:00+03:30", now, verr)
		want := time.Date(2026, 1, 31, 20, 30, 0, 0, time.UTC)
		if got == nil || !got.Equal(want) || got.Location() != time.UTC {
			t.Fatalf("got %v, want %v in UTC", got, want)
		}
	})
	for name, in := range map[string][2]string{
		"both":     {"1h", "2026-02-01T00:00:00Z"},
		"past":     {"", "2025-12-31T00:00:00Z"},
		"garbage":  {"", "next tuesday"},
		"too far":  {"", "2040-01-01T00:00:00Z"},
		"bad span": {"forever", ""},
	} {
		t.Run(name, func(t *testing.T) {
			verr := &ValidationError{}
			if got := resolveExpiration(in[0], in[1], now, verr); got != nil || verr.orNil() == nil {
				t.Fatalf("expected a validation error, got %v", got)
			}
		})
	}
}

func TestGenerateCode(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		code, err := GenerateCode(7)
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != 7 || !isValidCode(code) || strings.ContainsAny(code, "-_") {
			t.Fatalf("invalid code %q", code)
		}
		if seen[code] {
			t.Fatalf("duplicate code %q", code)
		}
		seen[code] = true
	}
	if _, err := GenerateCode(0); err == nil {
		t.Fatal("GenerateCode(0) should fail")
	}
}
