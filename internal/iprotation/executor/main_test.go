package executor

import (
	"net/netip"
	"testing"
)

func mustAddr(s string) netip.Addr {
	a, err := netip.ParseAddr(s)
	if err != nil {
		panic(err)
	}
	return a
}

func TestMain(m *testing.M) { m.Run() }
