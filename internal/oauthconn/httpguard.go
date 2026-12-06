package oauthconn

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// maxBody bounds every response agent-runner reads from a provider.
const maxBody = 1 << 20

// guardedClient is the HTTP client for every request to a provider: 10 s a
// request, no redirect to another host and at most 3 on the same one, and
// never a connection to a loopback, private, link-local, CGNAT/Tailscale,
// unique-local or metadata address, also when a name resolves to one. The
// check runs on the address actually dialled, so a name that changes between
// a lookup and the connection cannot slip past it.
func guardedClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("oauth: unexpected address %q", address)
			}
			if !publicAddr(ap.Addr()) {
				return fmt.Errorf("oauth: refusing to connect to %s: not a public address", ap.Addr())
			}
			return nil
		},
	}
	tr := &http.Transport{
		Proxy:                 nil, // straight to the provider: a proxy would dial for us, unchecked
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       10 * time.Second,
		CheckRedirect: sameHostRedirects,
	}
}

func sameHostRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= 3 {
		return errors.New("oauth: too many redirects")
	}
	if req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("oauth: not following a redirect to %s://%s", req.URL.Scheme, req.URL.Host)
	}
	return nil
}

var refused = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),       // CGNAT, Tailscale
	netip.MustParsePrefix("fd7a:115c:a1e0::/48"), // Tailscale
	netip.MustParsePrefix("fd00:ec2::254/128"),   // AWS metadata over IPv6
	netip.MustParsePrefix("192.0.0.0/24"),        // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),       // benchmarking; the sandbox's stand-in addresses
}

// publicAddr reports whether a is an address on the public internet.
func publicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsUnspecified() || a.IsLoopback() || a.IsPrivate() ||
		a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() ||
		a.IsMulticast() {
		return false // link-local covers 169.254.169.254, the metadata address
	}
	for _, p := range refused {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
