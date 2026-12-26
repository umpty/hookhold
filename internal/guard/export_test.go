package guard

import (
	"net"
	"net/netip"
)

// CheckOn is Check on a machine with other addresses.
func CheckOn(address netip.Addr, reach Reach, own func() ([]net.Addr, error)) error {
	return examine(address, reach, own)
}
