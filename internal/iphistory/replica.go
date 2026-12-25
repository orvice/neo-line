package iphistory

import (
	"crypto/rand"
	"encoding/hex"
	"os"
)

// newReplicaID builds a lease owner identity that is unique per process, so two
// replicas of the same host can never mistake each other's lease for their own.
func newReplicaID() string {
	host, _ := os.Hostname()
	if host == "" {
		host = "neo-line"
	}
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return host + "-" + hex.EncodeToString(buf[:])
}
