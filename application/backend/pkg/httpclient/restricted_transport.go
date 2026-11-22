package httpclient

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
)

var (
	ErrNonPublicAddress  = errors.New("restricted HTTP endpoint resolved to a non-public address")
	ErrNoResolvedAddress = errors.New("restricted HTTP endpoint resolved to no usable address")
	// Never follow a provider-controlled redirect into a second trust domain.
	ErrRedirectRefused = errors.New("restricted HTTP client refused redirect")
)

type IPResolver interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
}

type DialContextFunc func(context.Context, string, string) (net.Conn, error)

type RestrictedTransportOptions struct {
	AllowPrivate bool
	Resolver     IPResolver
	DialContext  DialContextFunc
}

// Validates every DNS answer at dial time and dials the IP literal; no proxy, so HTTP_PROXY cannot bypass it.
func NewRestrictedTransport(allowPrivate bool) *http.Transport {
	return NewRestrictedTransportWithOptions(RestrictedTransportOptions{AllowPrivate: allowPrivate})
}

// A DNS answer mixing public and non-public addresses is refused in full.
func NewRestrictedTransportWithOptions(options RestrictedTransportOptions) *http.Transport {
	resolver := options.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialContext := options.DialContext
	if dialContext == nil {
		dialContext = restrictedDialer(options.AllowPrivate).DialContext
	}

	transport := NewTransport()
	transport.Proxy = nil
	transport.Dial = nil
	transport.DialContext = restrictedDialContext(resolver, dialContext, options.AllowPrivate)
	transport.DialTLS = nil
	transport.DialTLSContext = nil
	return transport
}

// Callers with credentials in URLs must redact: net/http records the refused redirect URL in url.Error.
func RefuseRedirect(_ *http.Request, _ []*http.Request) error {
	return ErrRedirectRefused
}

func restrictedDialContext(
	resolver IPResolver,
	dialContext DialContextFunc,
	allowPrivate bool,
) DialContextFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || strings.TrimSpace(host) == "" || strings.TrimSpace(port) == "" {
			return nil, ErrNoResolvedAddress
		}

		addresses, err := resolveEndpoint(ctx, resolver, host)
		if err != nil {
			return nil, err
		}
		for _, candidate := range addresses {
			if _, ok := netip.AddrFromSlice(candidate.IP); !ok {
				return nil, ErrNoResolvedAddress
			}
			if !allowPrivate {
				if !IsPublicEndpointIP(candidate.IP) {
					return nil, ErrNonPublicAddress
				}
			}
		}

		var dialErrors []error
		for _, candidate := range addresses {
			if !addressMatchesNetwork(candidate.IP, network) {
				continue
			}
			conn, dialErr := dialContext(ctx, network, net.JoinHostPort(candidate.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			dialErrors = append(dialErrors, dialErr)
		}
		if len(dialErrors) == 0 {
			return nil, ErrNoResolvedAddress
		}
		return nil, errors.Join(dialErrors...)
	}
}

// Checks the address connect() is given, after any resolution: no DNS answer between the check and the dial counts.
func restrictedDialer(allowPrivate bool) *net.Dialer {
	if allowPrivate {
		return &net.Dialer{}
	}
	return &net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return ErrNoResolvedAddress
		}
		if ip := net.ParseIP(host); ip == nil || !IsPublicEndpointIP(ip) {
			return ErrNonPublicAddress
		}
		return nil
	}}
}

func resolveEndpoint(ctx context.Context, resolver IPResolver, host string) ([]net.IPAddr, error) {
	if literal := net.ParseIP(host); literal != nil {
		return []net.IPAddr{{IP: literal}}, nil
	}
	addresses, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		// Resolver errors often echo the host; return a stable, credential-free error but keep cancellation.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, ErrNoResolvedAddress
	}
	if len(addresses) == 0 {
		return nil, ErrNoResolvedAddress
	}
	return addresses, nil
}

func addressMatchesNetwork(ip net.IP, network string) bool {
	switch network {
	case "tcp4":
		return ip.To4() != nil
	case "tcp6":
		return ip.To4() == nil
	default:
		return true
	}
}

// The rule every restricted dial applies; an admission check that judges an IP literal uses it too.
func IsPublicEndpointIP(ip net.IP) bool {
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	address = address.Unmap()
	// netip calls ::/96, ::ffff:0:0/96 and fec0::/10 global unicast; IANA's global unicast is 2000::/3 alone.
	if address.Is6() && !ipv6GlobalUnicast.Contains(address) {
		return false
	}
	if !address.IsValid() || !address.IsGlobalUnicast() || address.IsPrivate() ||
		address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsMulticast() ||
		address.IsUnspecified() {
		return false
	}
	for _, prefix := range specialUsePrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

var ipv6GlobalUnicast = netip.MustParsePrefix("2000::/3")

// IANA special-purpose ranges netip's predicates miss; IPv4-mapped addresses are unmapped first.
var specialUsePrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.31.196.0/24"),
	netip.MustParsePrefix("192.52.193.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.175.48.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("100:0:0:1::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("2620:4f:8000::/48"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("5f00::/16"),
}
