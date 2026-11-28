package sshjob

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// cursorPattern accepts Redis Stream IDs ("<ms>-<seq>"), which is also the
// format used by the in-memory store.
var cursorPattern = regexp.MustCompile(`^[0-9]{1,20}-[0-9]{1,20}$`)

// ValidateCursor checks a caller-supplied cursor. The empty string is valid and
// means "from the start of the output".
func ValidateCursor(cursor string) error {
	if cursor == "" || cursorPattern.MatchString(cursor) {
		return nil
	}
	return fmt.Errorf("%w: cursor %q is not a value returned by a previous call", ErrInvalidArgument, cursor)
}

// compareIDs orders two stream IDs.
func compareIDs(a, b string) int {
	am, as := splitID(a)
	bm, bs := splitID(b)
	switch {
	case am != bm:
		if am < bm {
			return -1
		}
		return 1
	case as != bs:
		if as < bs {
			return -1
		}
		return 1
	}
	return 0
}

func splitID(id string) (uint64, uint64) {
	ms, seq, _ := strings.Cut(id, "-")
	m, _ := strconv.ParseUint(ms, 10, 64)
	s, _ := strconv.ParseUint(seq, 10, 64)
	return m, s
}
