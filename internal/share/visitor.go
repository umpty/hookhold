package share

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

const networkBits = 64

// Visitor tells who asks. Behind a proxy that is the last address the proxy wrote down, because otherwise
// one stranger would use up the part of everybody. Whoever is on this side of the proxy may lie about it.
// With IPv6 one visitor has a whole network of addresses.
func Visitor(request *http.Request) string {
	address := remote(request)

	parsed, err := netip.ParseAddr(address)
	if err != nil || parsed.Unmap().Is4() {
		return address
	}

	network, err := parsed.WithZone("").Prefix(networkBits)
	if err != nil {
		return address
	}

	return network.String()
}

func remote(request *http.Request) string {
	host, _, err := net.SplitHostPort(request.RemoteAddr)
	if err != nil {
		return request.RemoteAddr
	}

	peer := net.ParseIP(host)
	came := request.Header.Values("X-Forwarded-For")

	if peer == nil || !peer.IsLoopback() && !peer.IsPrivate() || len(came) == 0 {
		return host
	}

	last := came[len(came)-1]

	return strings.TrimSpace(last[strings.LastIndex(last, ",")+1:])
}
