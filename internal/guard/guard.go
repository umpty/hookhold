// Package guard decides which addresses the server may connect to.
//
// The check runs on the address of the socket, after the name was resolved, right before the connection is made.
// So a name that changes its address between two looks makes no difference.
package guard

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"
)

// Reach is how far a connection may go.
type Reach int

const (
	// Public allows addresses of the internet only.
	Public Reach = iota
	// Internal allows private networks and this machine too.
	Internal
)

const (
	dialTimeout = 10 * time.Second
	keepAlive   = 30 * time.Second
	bits6to4    = 2
	bitsIPv4    = 4
	bitsNAT64   = 12
)

// The reasons to refuse an address.
var (
	ErrInternal = errors.New("this address is in an internal network, which the target does not allow")
	ErrNever    = errors.New("this address is never allowed, because it is link local, multicast, reserved or gives out cloud credentials")
)

// Dialer makes connections that go no further than allowed.
func Dialer(reach Reach) *net.Dialer {
	return &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: keepAlive,
		Control: func(_, address string, _ syscall.RawConn) error {
			parsed, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("address: %w", err)
			}

			return Check(parsed.Addr(), reach)
		},
	}
}

// Check tells whether an address may be connected to.
func Check(address netip.Addr, reach Reach) error {
	return examine(address, reach, net.InterfaceAddrs)
}

func examine(address netip.Addr, reach Reach, own func() ([]net.Addr, error)) error {
	address = address.WithZone("").Unmap()

	if within(address, never()) {
		return ErrNever
	}

	// These addresses carry another one, and a gateway or the system would connect to that.
	if inner, found := carried(address); found {
		if err := examine(inner, reach, own); err != nil {
			return err
		}
	}

	if reach == Internal {
		return nil
	}

	if within(address, internal()) || isOwn(address, own) {
		return ErrInternal
	}

	return nil
}

func carried(address netip.Addr) (netip.Addr, bool) {
	if !address.Is6() || address.IsLoopback() {
		return netip.Addr{}, false
	}

	bytes := address.As16()

	switch {
	case netip.MustParsePrefix("64:ff9b::/96").Contains(address), netip.MustParsePrefix("::/96").Contains(address):
		return netip.AddrFrom4([bitsIPv4]byte(bytes[bitsNAT64:])), true
	case netip.MustParsePrefix("2002::/16").Contains(address):
		return netip.AddrFrom4([bitsIPv4]byte(bytes[bits6to4 : bits6to4+bitsIPv4])), true
	default:
		return netip.Addr{}, false
	}
}

// isOwn finds the addresses of this machine. Behind one that the internet knows there are services too that only listen here.
func isOwn(address netip.Addr, own func() ([]net.Addr, error)) bool {
	addresses, err := own()
	if err != nil {
		return true
	}

	for _, one := range addresses {
		if prefix, err := netip.ParsePrefix(one.String()); err == nil && prefix.Addr().WithZone("").Unmap() == address {
			return true
		}
	}

	return false
}

func within(address netip.Addr, networks []string) bool {
	for _, network := range networks {
		if netip.MustParsePrefix(network).Contains(address) {
			return true
		}
	}

	return false
}

func never() []string {
	return []string{
		"0.0.0.0/8",
		"169.254.0.0/16",
		"100.100.100.200/32", // credentials at Alibaba Cloud
		"168.63.129.16/32",   // Azure
		"192.0.0.0/24",       // Oracle Cloud has 192.0.0.192
		"224.0.0.0/4",
		"240.0.0.0/4",
		"::/128",
		"64:ff9b:1::/48",
		"100::/64",
		"2001::/32",
		"fd00:ec2::/32", // Amazon
		"fd20:ce::/32",  // Google Cloud
		"fe80::/10",
		"fec0::/10",
		"ff00::/8",
	}
}

func internal() []string {
	return []string{
		"10.0.0.0/8",
		"100.64.0.0/10",
		"127.0.0.0/8",
		"172.16.0.0/12",
		"192.0.2.0/24",
		"192.88.99.0/24",
		"192.168.0.0/16",
		"198.18.0.0/15",
		"198.51.100.0/24",
		"203.0.113.0/24",
		"::1/128",
		"2001:db8::/32",
		"3fff::/20",
		"5f00::/16",
		"fc00::/7",
	}
}
