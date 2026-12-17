// Package testnet hands tests loopback listeners and ports on
// serve.DefaultHost.
package testnet

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/stubbedev/laraveld/internal/serve"
)

// portBase and portSpan bound the ports Listen and FreePort hand out: below
// the kernel's ephemeral range, which ListenEphemeral and outgoing
// connections draw from, so no other test of the run is given one of them.
const (
	portBase = 20000
	portSpan = 12000
	network  = "tcp"
	anyPort  = 0
)

//nolint:gochecknoglobals // the one sequence of test ports every test of the process draws from
var ports atomic.Int64

// ListenEphemeral listens on a port the kernel picks from its ephemeral range
// until the test ends.
func ListenEphemeral(tb testing.TB) net.Listener {
	tb.Helper()

	listener, err := listenOn(tb, anyPort)
	if err != nil {
		tb.Fatalf("testnet: listen: %v", err)
	}

	return listener
}

// Listen listens until the test ends on a port that no other test of this
// process is handed, and returns it with the listener.
func Listen(tb testing.TB) (net.Listener, int) {
	tb.Helper()

	offset := int64(os.Getpid()) % portSpan

	for range portSpan {
		port := portBase + int((offset+ports.Add(1))%portSpan)

		listener, err := listenOn(tb, port)
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}

		if err != nil {
			tb.Fatalf("testnet: listen: %v", err)
		}

		return listener, port
	}

	tb.Fatalf("testnet: no free port in %d-%d", portBase, portBase+portSpan)

	return nil, 0
}

// FreePort is a port that is free now and that no other test of this
// process is handed.
func FreePort(tb testing.TB) int {
	tb.Helper()

	listener, port := Listen(tb)

	err := listener.Close()
	if err != nil {
		tb.Fatalf("testnet: close port %d: %v", port, err)
	}

	return port
}

// FreeAddr is the host:port of a FreePort, an address nothing listens on.
func FreeAddr(tb testing.TB) string {
	tb.Helper()

	return net.JoinHostPort(serve.DefaultHost, strconv.Itoa(FreePort(tb)))
}

func listenOn(tb testing.TB, port int) (net.Listener, error) {
	tb.Helper()

	listener, err := new(net.ListenConfig).Listen(tb.Context(), network,
		net.JoinHostPort(serve.DefaultHost, strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("listen on port %d: %w", port, err)
	}

	tb.Cleanup(func() { _ = listener.Close() })

	return listener, nil
}
