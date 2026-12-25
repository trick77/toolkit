package webfetch

import (
	"context"
	"fmt"
	"net"
	"syscall"
	"time"

	"github.com/trick77/toolkit/internal/netguard"
)

// GuardedControl is a net.Dialer Control hook that rejects connections to
// non-public IP addresses. It runs after DNS resolution with the concrete IP
// the socket is about to connect to, so it also blocks DNS-rebinding to a
// private target.
//
// It is exported so a caller that makes its own requests gets the same guard:
// set it as the Control of the net.Dialer its transport dials through.
//
// This replaces the SSRF protection that the deployment previously got for
// free by isolating the fetch sidecar on its own Docker network: with fetch
// now running in-process on the app network, a model-chosen (or prompt-
// injected) URL could otherwise reach loopback, RFC1918 hosts, or the cloud
// metadata endpoint (169.254.169.254). Blocking is done here, in the dialer,
// because that is the only place the real destination IP is known.
func GuardedControl(network, address string, c syscall.RawConn) error {
	if err := netguard.Control(network, address, c); err != nil {
		return fmt.Errorf("webfetch: %w", err)
	}
	return nil
}

// IsPublicIP reports whether ip is a globally-routable public unicast address
// the fetcher is allowed to reach. It is a strict allowlist: loopback, private
// (RFC1918 + ULA fc00::/7), link-local (incl. the 169.254.169.254 metadata
// endpoint), unspecified, broadcast, multicast, IPv6 outside 2000::/3, and the
// special-use ranges (documentation, benchmarking, carrier-grade NAT, 6to4 and
// the like) are rejected — only public unicast passes.
// A nil or malformed ip is not public.
//
// It judges an IP, never a hostname: checking a resolved name and then dialing
// it is open to DNS rebinding, so a guard for outbound connections belongs in
// GuardedControl. The rejected set may grow in any release.
func IsPublicIP(ip net.IP) bool { return netguard.IsPublicIP(ip) }

// dialControl is the net.Dialer Control hook used for all outbound requests. It
// is a package variable (defaulting to the SSRF guard) solely so in-package
// tests can relax it to reach a loopback httptest server; production always
// uses GuardedControl.
var dialControl = GuardedControl

// dialContext is the shared transport's DialContext. It builds the dialer per
// call so dialControl is read at dial time: the transport is created once for
// the process, and the test hook above must still take effect after that.
func dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return newDialer().DialContext(ctx, network, addr)
}

// newDialer bounds each dial: http.Transport detaches it from the request's
// deadline, and without one a host's first address, dead, holds the fetch
// until fetchTimeout while its next one is never tried.
func newDialer() *net.Dialer {
	return &net.Dialer{Timeout: 10 * time.Second, Control: dialControl}
}
