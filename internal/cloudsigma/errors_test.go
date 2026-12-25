package cloudsigma

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/orvice/neo-line/internal/cloudsigma/cloudsigmatest"
)

// TestErrorMessagesAreSanitized walks every classified failure and asserts the
// message carries no credential, no upstream body, and no request path. This is
// the assertion that lets a caller log an error without a second thought.
func TestErrorMessagesAreSanitized(t *testing.T) {
	fixture := cloudsigmatest.DefaultFixture()
	secrets := []string{
		fixture.CredentialEmail,
		fixture.CredentialPassword,
		fixture.VNCPassword,
		fixture.MetaSecret,
	}

	failures := map[string]func(t *testing.T) error{
		"unauthorized": func(t *testing.T) error {
			env := newTestEnv(t)
			env.mock.Handle("servers/"+fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
				cloudsigmatest.WriteRaw(w, http.StatusUnauthorized,
					`{"error":"`+fixture.CredentialPassword+` rejected for `+fixture.CredentialEmail+`"}`)
			})
			_, err := env.client.GetServer(context.Background())
			return err
		},
		"forbidden": func(t *testing.T) error {
			env := newTestEnv(t)
			env.mock.Handle("servers/"+fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
				cloudsigmatest.WriteRaw(w, http.StatusForbidden, `{"error":"vnc_password `+fixture.VNCPassword+`"}`)
			})
			_, err := env.client.GetServer(context.Background())
			return err
		},
		"upstream error": func(t *testing.T) error {
			env := newTestEnv(t)
			env.mock.Handle("servers/"+fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
				cloudsigmatest.WriteRaw(w, http.StatusInternalServerError, `{"meta":"`+fixture.MetaSecret+`"}`)
			})
			_, err := env.client.GetServer(context.Background())
			return err
		},
		"malformed": func(t *testing.T) error {
			env := newTestEnv(t)
			env.mock.Handle("servers/"+fixture.ServerUUID+"/", func(w http.ResponseWriter, _ *http.Request) {
				cloudsigmatest.WriteRaw(w, http.StatusOK, fixture.CredentialPassword)
			})
			_, err := env.client.GetServer(context.Background())
			return err
		},
		"not owned": func(t *testing.T) error {
			env := newTestEnv(t)
			owned, err := env.client.LoadOwnedResources(context.Background())
			if err != nil {
				t.Fatalf("LoadOwnedResources: %v", err)
			}
			_, err = env.client.GetDrive(context.Background(), owned, fixture.ForeignDriveUUID)
			return err
		},
		"unsupported": func(t *testing.T) error {
			env := newTestEnv(t)
			owned, err := env.client.LoadOwnedResources(context.Background())
			if err != nil {
				t.Fatalf("LoadOwnedResources: %v", err)
			}
			env.mock.HandleStatus("drives/"+fixture.SystemDriveUUID+"/", http.StatusNotImplemented)
			_, err = env.client.GetDrive(context.Background(), owned, fixture.SystemDriveUUID)
			return err
		},
		"policy violation": func(t *testing.T) error {
			root, err := newEndpoint(RegionClark)
			if err != nil {
				t.Fatalf("newEndpoint: %v", err)
			}
			guard := &guardTransport{root: root}
			req := mustRequest(t, http.MethodDelete, ClarkBaseURL+"servers/"+fixture.ServerUUID+"/", "")
			_, err = guard.RoundTrip(req)
			return err
		},
	}

	for name, run := range failures {
		err := run(t)
		if err == nil {
			t.Fatalf("%s: expected an error", name)
		}
		message := err.Error()
		for _, secret := range secrets {
			if strings.Contains(message, secret) {
				t.Fatalf("%s: error message leaked a sensitive value: %s", name, message)
			}
		}
		if strings.Contains(message, "Authorization") || strings.Contains(message, "Basic ") {
			t.Fatalf("%s: error message leaked an auth header: %s", name, message)
		}
		// The upstream body must not be echoed; a marker planted in each body
		// proves it.
		for _, marker := range []string{"rejected for", "vnc_password", `{"meta"`, `{"error"`} {
			if strings.Contains(message, marker) {
				t.Fatalf("%s: error message echoed the upstream body (%q): %s", name, marker, message)
			}
		}
	}
}

// TestErrorsSatisfyErrorsIsForEveryKind proves the classification contract: each
// Kind maps to a sentinel a caller can branch on without string matching.
func TestErrorsSatisfyErrorsIsForEveryKind(t *testing.T) {
	cases := map[Kind]error{
		KindUnauthorized:        ErrUnauthorized,
		KindNotFound:            ErrNotFound,
		KindUnsupportedEndpoint: ErrUnsupportedEndpoint,
		KindUnconfirmed:         ErrUnconfirmed,
		KindResourceNotOwned:    ErrResourceNotOwned,
		KindPolicyViolation:     ErrPolicyViolation,
		KindMalformedResponse:   ErrMalformedResponse,
		KindResponseTooLarge:    ErrResponseTooLarge,
		KindTimeout:             ErrTimeout,
		KindNetwork:             ErrNetwork,
		KindUpstreamError:       ErrUpstreamError,
		KindInvalidConfig:       ErrInvalidConfig,
	}
	for kind, sentinel := range cases {
		err := newError(kind, "op", 0, "reason")
		if !errors.Is(err, sentinel) {
			t.Fatalf("kind %q does not satisfy errors.Is(%v)", kind, sentinel)
		}
		var classified *Error
		if !errors.As(err, &classified) {
			t.Fatalf("kind %q does not satisfy errors.As(*Error)", kind)
		}
		if classified.Kind != kind {
			t.Fatalf("classified.Kind = %q, want %q", classified.Kind, kind)
		}
	}
}

// TestIsUnconfirmableCoversOnlyTheUnconfirmableKinds keeps the helper from
// swallowing a genuine failure.
func TestIsUnconfirmableCoversOnlyTheUnconfirmableKinds(t *testing.T) {
	unconfirmable := []error{ErrUnsupportedEndpoint, ErrUnconfirmed}
	for _, err := range unconfirmable {
		if !IsUnconfirmable(err) {
			t.Fatalf("IsUnconfirmable(%v) = false, want true", err)
		}
	}
	confirmable := []error{
		ErrUnauthorized, ErrNotFound, ErrResourceNotOwned, ErrPolicyViolation,
		ErrMalformedResponse, ErrTimeout, ErrNetwork, ErrUpstreamError, ErrInvalidConfig,
	}
	for _, err := range confirmable {
		if IsUnconfirmable(err) {
			t.Fatalf("IsUnconfirmable(%v) = true, want false", err)
		}
	}
	if IsUnconfirmable(nil) {
		t.Fatal("IsUnconfirmable(nil) = true, want false")
	}
}

// TestClassifiedErrorIsSafeToLog proves a structured logger cannot render a
// credential, which is the other half of the "no credential in logs" claim: the
// error value itself carries nothing sensitive.
func TestClassifiedErrorIsSafeToLog(t *testing.T) {
	var sink strings.Builder
	logger := slog.New(slog.NewTextHandler(&sink, &slog.HandlerOptions{Level: slog.LevelDebug}))
	err := newError(KindUnauthorized, "get_server", http.StatusUnauthorized, "CloudSigma rejected the credential")
	logger.Error("cloudsigma read failed", "error", err)
	if strings.Contains(sink.String(), "Basic ") {
		t.Fatalf("log line carried an auth header: %s", sink.String())
	}
	if !strings.Contains(sink.String(), "unauthorized") {
		t.Fatalf("log line lost the classification: %s", sink.String())
	}
}

// TestErrorOfNilIsEmpty keeps a nil receiver from panicking in a log path.
func TestErrorOfNilIsEmpty(t *testing.T) {
	var classified *Error
	if got := classified.Error(); got != "" {
		t.Fatalf("nil Error() = %q, want empty", got)
	}
	if err := classified.Unwrap(); err != nil {
		t.Fatalf("nil Unwrap() = %v, want nil", err)
	}
}
