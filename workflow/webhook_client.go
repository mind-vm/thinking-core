package workflow

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// webhookBlocked lists what a webhook may never reach beyond what netip
// already classifies: the ranges that reach a host's own network from outside
// it. The classified ones (loopback, private, link-local, unspecified,
// multicast) are tested separately in blockedWebhookAddr.
var webhookBlocked = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),  // carrier-grade NAT, where cloud providers put internal services
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking, routed internally by some networks
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved, and 255.255.255.255
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64: embeds an IPv4 address the checks above never see
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
	netip.MustParsePrefix("2002::/16"),      // 6to4: same, embedded
}

// blockedWebhookAddr reports whether a webhook may not connect to ip. The
// address is unmapped first: ::ffff:127.0.0.1 is loopback, and checking the
// 16-byte form would call it a public IPv6 address.
func blockedWebhookAddr(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, p := range webhookBlocked {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

var errWebhookTarget = errors.New("webhook target is a private or local address")

// guardDial is a net.Dialer.Control. It runs after name resolution, with the
// address the socket is about to connect to, so a host name that resolves to
// an internal address (or changes its answer between a check and the connect,
// DNS rebinding) is refused here whatever the URL said.
func guardDial(network, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("webhook dial: unreadable address %q: %w", address, err)
	}
	if blockedWebhookAddr(ap.Addr()) {
		return errWebhookTarget
	}
	return nil
}

// defaultWebhookClient is what delivers when the host application brings no
// client. Redirects are not followed: a public URL answering 302 to
// http://169.254.169.254/ is the classic way past an address check, and a
// receiver that moved should be re-registered, not chased. The dial guard
// would catch the hop anyway; refusing the hop also keeps the request from
// reaching a host the tenant never named. Proxies are ignored for the same
// reason: the guard would see the proxy's address, not the target's.
func defaultWebhookClient() *http.Client {
	d := &net.Dialer{Timeout: 5 * time.Second, Control: guardDial}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           d.DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			MaxIdleConnsPerHost:   2,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
