package iprotation

import (
	"regexp"
	"strings"
	"unicode"
)

// MaxSummaryLen caps the redacted summary stored on an operation.
const MaxSummaryLen = 256

const redacted = "[redacted]"

var (
	urlRE = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	// Authorization-style values: "Bearer abc", "Basic abc", "Token abc".
	authSchemeRE = regexp.MustCompile(`(?i)\b(bearer|basic|token)\s+[A-Za-z0-9._~+/=-]{6,}`)
	// key=value / key: value / "key":"value" for credential-like keys.
	kvRE = regexp.MustCompile(`(?i)(["']?(?:api[_-]?key|apikey|access[_-]?key|secret|token|password|passwd|pwd|credential|authorization|auth|signature|sig)["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;&"']+)`)
	// Long opaque blobs (hex / base64 / JWT-ish) that look like key material.
	blobRE = regexp.MustCompile(`\b[A-Za-z0-9+/=_-]{32,}\b`)
)

// Redact removes material that must never reach persisted history or API
// responses: URLs (endpoints often embed tokens), credential-looking key/value
// pairs, authorization values, long opaque blobs and any caller-supplied
// secret. Control characters become spaces and runs of whitespace collapse.
// Result length is not capped here; callers apply their own limit.
func Redact(s string, secrets ...string) string {
	for _, sec := range secrets {
		if len(strings.TrimSpace(sec)) >= 4 {
			s = strings.ReplaceAll(s, sec, redacted)
		}
	}
	s = urlRE.ReplaceAllString(s, "[url]")
	s = authSchemeRE.ReplaceAllString(s, "$1 "+redacted)
	s = kvRE.ReplaceAllString(s, "${1}"+redacted)
	s = blobRE.ReplaceAllString(s, redacted)
	return collapseSpace(s)
}

// RedactSummary redacts provider- or transport-derived text for storage as an
// operation summary and caps it at MaxSummaryLen characters.
func RedactSummary(s string, secrets ...string) string {
	return truncateRunes(Redact(s, secrets...), MaxSummaryLen)
}

func collapseSpace(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}
