// Package httppost implements the shared HTTP POST iprotation.Provider used by
// every Server that rotates its public IPv4 through a vendor endpoint.
//
// A Provider is built from exactly one stored configuration (a Binding) and can
// only ever contact that Binding's endpoint: callers cannot pass a URL, host or
// header. The endpoint and credential are write-only secrets, so every value
// that holds them redacts itself when formatted, logged or marshalled, and
// every failure is reported through fixed, provider-text-free summaries.
package httppost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
)

const redactedText = "[redacted]"

// Secret holds a credential or endpoint URL. It prints as "[redacted]" through
// fmt, log/slog, JSON and text marshalling, so an accidental log line, error
// wrap or API response cannot leak the value. Call Reveal at the single point
// where the value is actually used.
type Secret struct{ v string }

// NewSecret wraps a secret value.
func NewSecret(v string) Secret { return Secret{v: v} }

// Reveal returns the underlying value. Use it only to build an outgoing request.
func (s Secret) Reveal() string { return s.v }

// IsSet reports whether a value is present.
func (s Secret) IsSet() bool { return s.v != "" }

func (Secret) String() string               { return redactedText }
func (Secret) GoString() string             { return redactedText }
func (Secret) MarshalText() ([]byte, error) { return []byte(redactedText), nil }
func (Secret) MarshalJSON() ([]byte, error) { return json.Marshal(redactedText) }
func (Secret) LogValue() slog.Value         { return slog.StringValue(redactedText) }

// Format makes every fmt verb print the redacted marker.
func (Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redactedText) }

// CredentialResolver turns a credential reference name (the non-secret
// credential_ref stored in a config) into the secret it points to. It is the
// protected alternative to storing an inline credential.
type CredentialResolver interface {
	Resolve(ctx context.Context, ref string) (Secret, error)
}
