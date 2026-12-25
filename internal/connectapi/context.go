package connectapi

import (
	"context"
	"strings"

	"github.com/orvice/neo-line/internal/store"
)

type ctxKey int

const (
	sessionCtxKey ctxKey = iota
	sessionHolderCtxKey
	certAccessTokenCtxKey
	certAccessTokenHolderCtxKey
)

const storeCertAccessTokenPrefix = "nlct_"

type certAccessTokenHolder struct {
	token *store.CertificateAccessToken
}

// sessionHolder lets the audit interceptor (outermost) observe the session
// resolved by the auth interceptor (inner), so failed and successful calls are
// both attributed.
//
// session is recorded as soon as GetSession resolves it, before any permission
// check. That is deliberate: a call the auth interceptor refuses is still
// attributable to a real person, and "who tried to do this" is exactly what an audit
// row exists to answer. Recording it only on the allowed path would leave every
// denial with an empty actor.
//
// handlerReached records whether the inner handler actually ran. It is what lets the
// audit interceptor tell its own pre-handler denial from a domain denial raised
// inside the handler — the difference between "write the row here" and "the domain
// service already wrote it".
type sessionHolder struct {
	session        *store.Session
	handlerReached bool
}

func withSession(ctx context.Context, s store.Session) context.Context {
	if holder, ok := ctx.Value(sessionHolderCtxKey).(*sessionHolder); ok {
		holder.session = &s
	}
	return context.WithValue(ctx, sessionCtxKey, s)
}

// recordSession attributes the call to s without marking the handler as reached.
// The auth interceptor calls it immediately after resolving the session, so a
// subsequent denial still carries the real actor.
func recordSession(ctx context.Context, s store.Session) {
	if holder, ok := ctx.Value(sessionHolderCtxKey).(*sessionHolder); ok {
		holder.session = &s
	}
}

// markHandlerReached records that the handler is about to run.
func markHandlerReached(ctx context.Context) {
	if holder, ok := ctx.Value(sessionHolderCtxKey).(*sessionHolder); ok {
		holder.handlerReached = true
	}
}

func withSessionHolder(ctx context.Context) (context.Context, *sessionHolder) {
	holder := &sessionHolder{}
	return context.WithValue(ctx, sessionHolderCtxKey, holder), holder
}

// sessionFromContext returns the authenticated session attached by the auth
// interceptor. Public procedures have no session.
func sessionFromContext(ctx context.Context) (store.Session, bool) {
	s, ok := ctx.Value(sessionCtxKey).(store.Session)
	return s, ok
}

func bearerToken(header string) string {
	const prefix = "Bearer "
	if len(header) > len(prefix) && strings.EqualFold(header[:len(prefix)], prefix) {
		return strings.TrimSpace(header[len(prefix):])
	}
	return ""
}

func withCertAccessToken(ctx context.Context, t store.CertificateAccessToken) context.Context {
	if holder, ok := ctx.Value(certAccessTokenHolderCtxKey).(*certAccessTokenHolder); ok {
		holder.token = &t
	}
	return context.WithValue(ctx, certAccessTokenCtxKey, t)
}

func withCertAccessTokenHolder(ctx context.Context) (context.Context, *certAccessTokenHolder) {
	holder := &certAccessTokenHolder{}
	return context.WithValue(ctx, certAccessTokenHolderCtxKey, holder), holder
}

func certAccessTokenFromContext(ctx context.Context) (store.CertificateAccessToken, bool) {
	t, ok := ctx.Value(certAccessTokenCtxKey).(store.CertificateAccessToken)
	return t, ok
}
