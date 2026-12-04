package store

import (
	"errors"
	"testing"
)

func TestResolveVisibility(t *testing.T) {
	cases := []struct {
		name, value, fallback, want string
		wantErr                     bool
	}{
		{name: "create omitted defaults to public", value: "", fallback: VisibilityPublic, want: VisibilityPublic},
		{name: "update omitted keeps restricted", value: "", fallback: VisibilityLoginRequired, want: VisibilityLoginRequired},
		{name: "update omitted on legacy record is public", value: "", fallback: "", want: VisibilityPublic},
		{name: "explicit restricted", value: VisibilityLoginRequired, fallback: VisibilityPublic, want: VisibilityLoginRequired},
		{name: "explicit public overrides restricted", value: VisibilityPublic, fallback: VisibilityLoginRequired, want: VisibilityPublic},
		{name: "unknown value rejected", value: "members", fallback: VisibilityPublic, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveVisibility(tc.value, tc.fallback)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidVisibility) {
					t.Fatalf("err = %v, want ErrInvalidVisibility", err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestRestrictedFailsClosed(t *testing.T) {
	for value, want := range map[string]bool{
		"":                      false, // legacy record
		VisibilityPublic:        false,
		VisibilityLoginRequired: true,
		"garbage":               true, // corrupt data must never leak to visitors
	} {
		if got := (Server{Visibility: value}).IsRestricted(); got != want {
			t.Errorf("Server{%q}.IsRestricted() = %v, want %v", value, got, want)
		}
		if got := (Monitor{Visibility: value}).IsRestricted(); got != want {
			t.Errorf("Monitor{%q}.IsRestricted() = %v, want %v", value, got, want)
		}
	}
}
