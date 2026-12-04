package shortener

import (
	"crypto/rand"
	"fmt"
)

const base62Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// GenerateCode returns a cryptographically random base62 string of length n.
// With 7 characters there are 62^7 ≈ 3.5 trillion possible codes, so
// collisions are rare; the service retries when one happens.
func GenerateCode(n int) (string, error) {
	if n <= 0 {
		return "", fmt.Errorf("code length must be positive, got %d", n)
	}
	// Reject bytes >= 248 (the largest multiple of 62 below 256) so every
	// character is equally likely (no modulo bias).
	const limit = 256 - 256%len(base62Alphabet)

	code := make([]byte, 0, n)
	buf := make([]byte, n*2)
	for len(code) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("read random bytes: %w", err)
		}
		for _, b := range buf {
			if int(b) >= limit {
				continue
			}
			code = append(code, base62Alphabet[int(b)%len(base62Alphabet)])
			if len(code) == n {
				break
			}
		}
	}
	return string(code), nil
}
