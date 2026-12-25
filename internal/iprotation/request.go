package iprotation

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MinIdempotencyKeyLen = 8
	MaxIdempotencyKeyLen = 128
	MaxReasonLen         = 200
)

// ErrInvalidIdempotencyKey is returned for keys outside 8-128 chars of
// [A-Za-z0-9_-].
var ErrInvalidIdempotencyKey = errors.New("idempotency_key must be 8-128 characters of [A-Za-z0-9_-]")

var idempotencyKeyRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ValidateIdempotencyKey checks the client-supplied idempotency key.
func ValidateIdempotencyKey(key string) error {
	if len(key) < MinIdempotencyKeyLen || len(key) > MaxIdempotencyKeyLen || !idempotencyKeyRE.MatchString(key) {
		return ErrInvalidIdempotencyKey
	}
	return nil
}

// SanitizeReason normalises an operator-supplied reason: control characters
// become spaces, whitespace is collapsed, secret-looking material is redacted
// and the result is capped at MaxReasonLen characters.
func SanitizeReason(reason string) string {
	return truncateRunes(Redact(reason), MaxReasonLen)
}

// RequestHash fingerprints the parameters of a submit request so that a replay
// of an idempotency key can be told apart from a conflicting reuse. Inputs must
// already be canonical (canonical IPv4, sanitized reason). Fields are length
// prefixed so no two parameter tuples share an encoding.
func RequestHash(serverID, expectedCurrentIP, reason string) string {
	h := sha256.New()
	for _, f := range []string{"neoline.iprotation.submit.v1", serverID, expectedCurrentIP, reason} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		h.Write(n[:])
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return strings.TrimRightFunc(string(r[:max]), unicode.IsSpace)
}
