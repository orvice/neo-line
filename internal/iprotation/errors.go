package iprotation

import "errors"

// ErrInvalidResult is returned when a provider Result or a completion request
// is internally inconsistent.
var ErrInvalidResult = errors.New("invalid rotation result")
