package guard_test

import (
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/umpty/hookhold/internal/assert"
	"github.com/umpty/hookhold/internal/guard"
)

func TestTellsNetworksApart(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		addresses []string
		public    error
		internal  error
	}{
		{[]string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111", "172.32.0.1", "100.128.0.1", "::ffff:1.1.1.1", "64:ff9b::1.1.1.1"}, nil, nil},
		{
			[]string{
				"127.0.0.1", "127.9.9.9", "10.0.0.1", "172.16.0.1", "172.31.255.255", "192.168.1.1", "100.64.0.1", "198.18.0.1",
				"::1", "fc00::1", "fd12:3456::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "64:ff9b::10.0.0.1", "2002:0a00:0001::1",
				"::127.0.0.1", "2001:db8::1",
			},
			guard.ErrInternal, nil,
		},
		{
			[]string{
				"0.0.0.0", "0.1.2.3", "169.254.169.254", "169.254.170.2", "100.100.100.200", "168.63.129.16", "192.0.0.192", "224.0.0.1",
				"255.255.255.255", "::", "fe80::1", "fe80::1%eth0", "fd00:ec2::254", "fd20:ce::254", "ff02::1", "::ffff:169.254.169.254",
				"64:ff9b::169.254.169.254", "2002:a9fe:a9fe::1", "::169.254.169.254", "2001::1", "64:ff9b:1::1",
			},
			guard.ErrNever, guard.ErrNever,
		},
	} {
		for _, text := range test.addresses {
			address := netip.MustParseAddr(text)
			if err := guard.Check(address, guard.Public); !errors.Is(err, test.public) {
				t.Errorf("%s in public: %v, want %v", text, err, test.public)
			}

			if err := guard.Check(address, guard.Internal); !errors.Is(err, test.internal) {
				t.Errorf("%s in an internal network: %v, want %v", text, err, test.internal)
			}
		}
	}
}

func TestRefusesTheAddressesOfThisMachine(t *testing.T) {
	t.Parallel()

	for _, address := range assert.Must(net.InterfaceAddrs())(t) {
		err := guard.Check(netip.MustParsePrefix(address.String()).Addr(), guard.Public)
		assert.True(t, "the address is refused", err != nil)
	}
}

// The spellings are resolved by the system, so the check has to see what comes out.
func TestChecksWhatANameResolvesTo(t *testing.T) {
	t.Parallel()

	listener := assert.Must((&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0"))(t)
	defer assert.Close(t, listener)

	_, port, found := strings.Cut(listener.Addr().String(), ":")
	assert.True(t, "there is a port", found)

	for _, host := range []string{"localhost", "127.0.0.1", "[::ffff:127.0.0.1]", "0.0.0.0", "[::]"} {
		_, err := guard.Dialer(guard.Public).DialContext(t.Context(), "tcp", host+":"+port)
		assert.True(t, host+" is refused", err != nil)
	}

	conn := assert.Must(guard.Dialer(guard.Internal).DialContext(t.Context(), "tcp", listener.Addr().String()))(t)
	assert.Close(t, conn)
}
