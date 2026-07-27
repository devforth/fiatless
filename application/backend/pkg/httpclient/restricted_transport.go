package httpclient

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

var (
	// ErrNonPublicAddress means that at least one address returned for a
	// restricted endpoint was not publicly routable. The error deliberately
	// omits the host and address so deployment credentials cannot enter logs.
	ErrNonPublicAddress = errors.New("restricted HTTP endpoint resolved to a non-public address")
	// ErrNoResolvedAddress means DNS returned no usable address for the requested
	// network family.
	ErrNoResolvedAddress = errors.New("restricted HTTP endpoint resolved to no usable address")
	// ErrRedirectRefused is returned by RefuseRedirect. Dynamic service clients
	// must never follow a provider-controlled redirect to a second trust domain.
	ErrRedirectRefused = errors.New("restricted HTTP client refused redirect")
)

// IPResolver is the part of net.Resolver needed by RestrictedTransportOptions.
// It is exported so address-policy tests and deployments with an audited
// resolver can inject deterministic resolution without changing dial policy.
type IPResolver interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
}

// DialContextFunc matches net.Dialer.DialContext.
type DialContextFunc func(context.Context, string, string) (net.Conn, error)

// RestrictedTransportOptions configures a DNS-rebinding-resistant transport.
// Resolver and DialContext are dependency-injection seams; production callers
// normally set only AllowPrivate.
type RestrictedTransportOptions struct {
	AllowPrivate bool
	Resolver     IPResolver
	DialContext  DialContextFunc
}

// NewRestrictedTransport returns an HTTP transport that resolves the target at
// connection time, validates every DNS answer, and dials a validated IP literal.
// Proxy use is disabled so HTTP_PROXY cannot bypass the endpoint policy.
func NewRestrictedTransport(allowPrivate bool) *http.Transport {
	return NewRestrictedTransportWithOptions(RestrictedTransportOptions{AllowPrivate: allowPrivate})
}

// NewRestrictedTransportWithOptions is the injectable form of
// NewRestrictedTransport. A DNS response containing both public and non-public
// answers is rejected in full; the dialer never gets a chance to select the
// unsafe answer.
func NewRestrictedTransportWithOptions(options RestrictedTransportOptions) *http.Transport {
	resolver := options.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialContext := options.DialContext
	if dialContext == nil {
		dialer := &net.Dialer{}
		dialContext = dialer.DialContext
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.Dial = nil
	transport.DialContext = restrictedDialContext(resolver, dialContext, options.AllowPrivate)
	transport.DialTLS = nil
	transport.DialTLSContext = nil
	return transport
}

// RefuseRedirect is suitable for http.Client.CheckRedirect. Callers that place
// credentials in URLs must wrap net/http errors with a redacted public error;
// net/http itself records the rejected redirect URL in url.Error.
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
				if !isPublicEndpointIP(candidate.IP) {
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

func resolveEndpoint(ctx context.Context, resolver IPResolver, host string) ([]net.IPAddr, error) {
	if literal := net.ParseIP(host); literal != nil {
		return []net.IPAddr{{IP: literal}}, nil
	}
	addresses, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		// Resolver errors often echo the queried host. Keep the externally visible
		// error stable and credential-free while retaining cancellation semantics.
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

func isPublicEndpointIP(ip net.IP) bool {
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	address = address.Unmap()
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

// IANA special-purpose ranges which netip's broad predicates do not all reject.
// IPv4-mapped IPv6 addresses are unmapped before this table is consulted.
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
