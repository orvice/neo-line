package k8s

import (
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// isNotFound reports whether err is a Kubernetes not-found.
//
// The API machinery status error is checked by code rather than by matching the
// message, so the answer does not depend on the API server's wording. A plain
// context cancellation is not a not-found and falls through.
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	if apierrors.IsNotFound(err) {
		return true
	}
	return errors.Is(err, ErrResourceNotFound)
}
