package store

import (
	"errors"
	"fmt"
)

const (
	// VisibilityPublic items are shown to everyone, including anonymous
	// visitors of the status page.
	VisibilityPublic = "public"
	// VisibilityLoginRequired items are shown only to signed-in users.
	VisibilityLoginRequired = "login_required"
)

// ErrInvalidVisibility is returned when a visibility value is not one of the
// supported constants.
var ErrInvalidVisibility = errors.New("invalid visibility")

// ResolveVisibility validates a client-supplied visibility and applies the
// fallback when it is empty. Creation passes VisibilityPublic as the fallback;
// updates pass the stored value so an omitted field keeps the current setting.
// A stored empty value (a record from before the field existed) resolves to
// public.
func ResolveVisibility(value, fallback string) (string, error) {
	switch value {
	case VisibilityPublic, VisibilityLoginRequired:
		return value, nil
	case "":
		if fallback == "" {
			return VisibilityPublic, nil
		}
		return fallback, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidVisibility, value)
	}
}

// NormalizeVisibility maps a stored value to a concrete one. Empty means
// public (legacy records). Any unrecognised value is treated as login-required
// so a corrupt record can never leak to anonymous visitors.
func NormalizeVisibility(value string) string {
	switch value {
	case "", VisibilityPublic:
		return VisibilityPublic
	default:
		return VisibilityLoginRequired
	}
}

// IsRestricted reports whether the server is hidden from anonymous visitors.
func (s Server) IsRestricted() bool {
	return NormalizeVisibility(s.Visibility) != VisibilityPublic
}

// IsRestricted reports whether the monitor itself is hidden from anonymous
// visitors. It does not consider the owning server's visibility.
func (m Monitor) IsRestricted() bool {
	return NormalizeVisibility(m.Visibility) != VisibilityPublic
}
