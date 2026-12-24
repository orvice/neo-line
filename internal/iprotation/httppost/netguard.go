package httppost

import (
	"net/netip"
	"syscall"

	"github.com/orvice/neo-line/internal/iprotation"
)

// ErrDestinationBlocked is returned by the dialer when the resolved address is
// not a permitted destination. The address is intentionally not included.
var ErrDestinationBlocked = iprotation.ErrDestinationBlocked

func destinationAllowed(ip netip.Addr) bool {
	return iprotation.DestinationAllowed(ip)
}

func guardControl(allowPrivate bool) func(network, address string, _ syscall.RawConn) error {
	return iprotation.DialGuardControl(allowPrivate)
}
