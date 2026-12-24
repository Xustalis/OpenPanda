// SPDX-License-Identifier: AGPL-3.0-or-later

package security

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// ProxyTargetMetadata reports whether rawurl names a cloud metadata service
// that an egress proxy would resolve outside this process. GuardedDialContext
// only sees the proxy address on such a connection, so the target has to be
// resolved and judged here, before the request carries a credential into the
// proxy. A name the local resolver cannot answer is allowed through: a
// proxy-only split-DNS deployment still has to work.
func ProxyTargetMetadata(rawurl string) bool {
	if !proxyConfigured() {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(rawurl))
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := u.Hostname()
	if MetadataHost(host) {
		return true
	}
	if _, ok := parseFlexibleAddr(host); ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return false
	}
	for _, ip := range ips {
		if MetadataHost(ip.String()) {
			return true
		}
	}
	return false
}

// proxyConfigured reports an egress proxy in the order net/http reads one.
func proxyConfigured() bool {
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

// cleanHost trims whitespace, strips any port, brackets, and trailing dots,
// and folds to lowercase.
func cleanHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return strings.TrimRight(host, ".")
}

// parseFlexibleAddr parses standard IPv4/IPv6 literals, IPv6 literals with
// zone identifiers (including URL-escaped %25), and POSIX inet_aton
// non-canonical IPv4 forms (decimal, hex, octal, and 1-3 part shorthand).
func parseFlexibleAddr(host string) (netip.Addr, bool) {
	host = cleanHost(host)
	if host == "" {
		return netip.Addr{}, false
	}
	host = strings.Replace(host, "%25", "%", 1)
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().WithZone(""), true
	}
	if addr, ok := parseLegacyIPv4(host); ok {
		return addr, true
	}
	return netip.Addr{}, false
}

// parseLegacyIPv4 parses non-canonical IPv4 notation accepted by inet_aton:
// 1 to 4 dot-separated parts in decimal, octal (leading 0), or hex (0x/0X).
func parseLegacyIPv4(host string) (netip.Addr, bool) {
	parts := strings.Split(host, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return netip.Addr{}, false
	}
	vals := make([]uint64, len(parts))
	for i, part := range parts {
		if part == "" || !isLegacyIPv4Part(part) {
			return netip.Addr{}, false
		}
		v, err := strconv.ParseUint(part, 0, 32)
		if err != nil {
			return netip.Addr{}, false
		}
		vals[i] = v
	}
	var ip uint32
	switch len(vals) {
	case 1:
		ip = uint32(vals[0])
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1])
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1]<<16 | vals[2])
	case 4:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xff || vals[3] > 0xff {
			return netip.Addr{}, false
		}
		ip = uint32(vals[0]<<24 | vals[1]<<16 | vals[2]<<8 | vals[3])
	}
	return netip.AddrFrom4([4]byte{byte(ip >> 24), byte(ip >> 16), byte(ip >> 8), byte(ip)}), true
}

func isLegacyIPv4Part(part string) bool {
	s := part
	isHex := false
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
		isHex = true
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			continue
		}
		if isHex && ((c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			continue
		}
		return false
	}
	return true
}

// MetadataHost reports whether host names an address a cloud instance uses
// to hand out its own credentials — the 169.254.169.254 (AWS, Azure, GCP,
// DigitalOcean, OpenStack) and 100.100.100.200 (Alibaba Cloud) metadata
// services, plus the whole link-local range they live in.
//
// It matters because the panel takes an endpoint URL from an HTTP request
// body and then dials it from the host. A caller who holds the panel token
// can point a model endpoint at the metadata service and read the answer
// back through the console's own "test this model" round trip: a token
// leak becomes a cloud-credential leak, with the daemon as the confused
// deputy.
//
// Link-local covers fe80::/10 as well, where the same trick works over
// IPv6.
var (
	awsIMDSv4 = netip.MustParseAddr("169.254.169.254")
	awsIMDSv6 = netip.MustParseAddr("fd00:ec2::254")
	aliIMDSv4 = netip.MustParseAddr("100.100.100.200")
)

var metadataDNSNames = map[string]bool{
	"metadata.google.internal":   true,
	"metadata.goog":              true,
	"metadata.aws.internal":      true,
	"instance-data.ec2.internal": true,
	"instance-data":              true,
}

func MetadataHost(host string) bool {
	host = cleanHost(host)
	if host == "" {
		return false
	}
	if metadataDNSNames[host] {
		return true
	}
	addr, ok := parseFlexibleAddr(host)
	if !ok {
		return false
	}
	// The Alibaba metadata address sits in CGNAT space (100.64/10), which is
	// otherwise legitimate — so match via unmapped addr (also covers ::ffff:
	// mapped forms, zone IDs, and non-canonical IPv4). Also block AWS IPv6 IMDS.
	if addr == aliIMDSv4 || addr == awsIMDSv4 || addr == awsIMDSv6 {
		return true
	}
	return addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast()
}

// PrivateHost reports whether host resolves to an address inside the
// host's own network: RFC1918 space, carrier-grade NAT, and IPv6 unique
// local addresses. A browser push endpoint or a model endpoint should
// normally name a public service, so a request that names a private address
// is either a mistake or a probe — but note that a *model* endpoint on the
// LAN (a self-hosted Ollama, a vLLM box) is a legitimate use, which is why
// this is separate from MetadataHost.
var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

func PrivateHost(host string) bool {
	host = cleanHost(host)
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr, ok := parseFlexibleAddr(host)
	if !ok {
		return false
	}
	return addr.IsPrivate() || addr.IsLoopback() || addr.IsUnspecified() || cgnatPrefix.Contains(addr)
}

// CheckEndpointHost validates the host of an endpoint a request asked the
// daemon to dial. Metadata addresses are refused outright: no legitimate
// model or push service lives there, and reaching one turns the daemon into
// a credential proxy.
//
// allowPrivate keeps RFC1918 and loopback addressable — that is what makes
// a self-hosted model on the LAN or on this machine configurable at all.
func CheckEndpointHost(host string, allowPrivate bool) error {
	host = cleanHost(host)
	if host == "" {
		return fmt.Errorf("endpoint: missing host")
	}
	if MetadataHost(host) {
		return fmt.Errorf("endpoint: %q is a cloud metadata address and must not be dialed", host)
	}
	if !allowPrivate && PrivateHost(host) {
		return fmt.Errorf("endpoint: %q is a private address and must not be dialed", host)
	}
	return nil
}

// GuardedDialContext wraps a dialer so no connection is ever made to a cloud
// metadata address. The host checks above see the name as written; this one
// sees the address actually dialed, which closes DNS rebinding (a public name
// whose answer is 169.254.169.254) and a redirect to such an address.
//
// Private and loopback addresses stay dialable on purpose: a self-hosted model
// or push service on the LAN is a normal deployment, and the metadata range is
// the one that hands out the host's own credentials.
func GuardedDialContext(d *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	if d == nil {
		d = &net.Dialer{Timeout: 10 * time.Second}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		// A literal address (including non-canonical IPv4 and IPv6 zone IDs)
		// or known metadata DNS name is checked before any dial or lookup.
		if MetadataHost(host) {
			return nil, fmt.Errorf("endpoint: refusing to dial the metadata address %s", host)
		}
		if _, ok := parseFlexibleAddr(host); ok {
			return d.DialContext(ctx, network, address)
		}
		// A name is resolved here and every candidate address is checked, so a
		// rebind between the name check and the connection gains nothing.
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("endpoint: resolve %s: %w", host, err)
		}
		var firstErr error
		for _, ip := range ips {
			if MetadataHost(ip.String()) {
				continue
			}
			conn, derr := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if derr == nil {
				return conn, nil
			}
			if firstErr == nil {
				firstErr = derr
			}
		}
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, fmt.Errorf("endpoint: %s resolves only to addresses that must not be dialed", host)
	}
}
