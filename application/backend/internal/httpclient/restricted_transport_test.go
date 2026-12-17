package httpclient

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

type staticResolver struct {
	addresses []net.IPAddr
	err       error
	calls     atomic.Int64
}

func (r *staticResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	r.calls.Add(1)
	return r.addresses, r.err
}

func TestRestrictedTransportRejectsMixedPublicAndPrivateDNSBeforeDial(t *testing.T) {
	resolver := &staticResolver{addresses: []net.IPAddr{
		{IP: net.ParseIP("93.184.216.34")},
		{IP: net.ParseIP("127.0.0.1")},
	}}
	var dialCalls atomic.Int64
	transport := NewRestrictedTransportWithOptions(RestrictedTransportOptions{
		Resolver: resolver,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, errors.New("must not dial")
		},
	})

	_, err := transport.DialContext(context.Background(), "tcp", "mixed.example:443")
	if !errors.Is(err, ErrNonPublicAddress) {
		t.Fatalf("mixed DNS result error = %v, want ErrNonPublicAddress", err)
	}
	if resolver.calls.Load() != 1 || dialCalls.Load() != 0 {
		t.Fatalf("resolver calls = %d, dial calls = %d", resolver.calls.Load(), dialCalls.Load())
	}
	if transport.Proxy != nil {
		t.Fatal("restricted transport unexpectedly permits proxy selection")
	}
}

func TestRestrictedTransportResolvesAtEveryDial(t *testing.T) {
	resolver := &staticResolver{addresses: []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}}
	var dialCalls atomic.Int64
	dialFailure := errors.New("deterministic test dial failure")
	transport := NewRestrictedTransportWithOptions(RestrictedTransportOptions{
		Resolver: resolver,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, dialFailure
		},
	})
	for range 2 {
		if _, err := transport.DialContext(context.Background(), "tcp", "public.example:443"); !errors.Is(err, dialFailure) {
			t.Fatalf("dial = %v, want the dialer's own failure", err)
		}
	}
	if resolver.calls.Load() != 2 || dialCalls.Load() != 2 {
		t.Fatalf("resolver calls = %d, dial calls = %d, want 2 each", resolver.calls.Load(), dialCalls.Load())
	}
}

func TestRestrictedTransportRejectsSpecialUseRanges(t *testing.T) {
	for _, raw := range []string{
		"10.0.0.1", "100.64.0.1", "169.254.1.1", "192.0.2.1",
		"198.18.0.1", "203.0.113.1", "::1", "fc00::1", "fe80::1",
		"2001:db8::1", "64:ff9b::1", "100:0:0:1::1", "2620:4f:8000::1",
		"3fff::1",
	} {
		t.Run(raw, func(t *testing.T) {
			resolver := &staticResolver{addresses: []net.IPAddr{{IP: net.ParseIP(raw)}}}
			transport := NewRestrictedTransportWithOptions(RestrictedTransportOptions{Resolver: resolver})
			_, err := transport.DialContext(context.Background(), "tcp", "endpoint.example:443")
			if !errors.Is(err, ErrNonPublicAddress) {
				t.Fatalf("address %s error = %v, want ErrNonPublicAddress", raw, err)
			}
		})
	}
}

// netip calls ::/96, ::ffff:0:0/96 and fec0::/10 global unicast, and they were dialed.
func TestRestrictedTransportDialsOnlyPublicFormsOfAnAddress(t *testing.T) {
	for _, form := range []struct {
		address string
		public  bool
	}{
		{"[::127.0.0.1]:443", false},         // IPv4-compatible, deprecated
		{"[::ffff:0:127.0.0.1]:443", false},  // IPv4-translated
		{"[fec0::1]:443", false},             // site-local, deprecated
		{"[::ffff:127.0.0.1]:443", false},    // IPv4-mapped
		{"[64:ff9b::7f00:1]:443", false},     // NAT64
		{"[2002:7f00:1::]:443", false},       // 6to4
		{"[fd00:ec2::254]:443", false},       // a cloud's metadata, unique local
		{"[fe80::1%25lo]:443", false},        // link-local with a zone
		{"93.184.216.34:443", true},          // public IPv4
		{"[2606:2800:220:1::248]:443", true}, // public IPv6
		{"[::ffff:93.184.216.34]:443", true}, // a public IPv4, mapped
	} {
		dialed := ""
		transport := NewRestrictedTransportWithOptions(RestrictedTransportOptions{
			Resolver: &staticResolver{err: errors.New("a literal needs no resolver")},
			DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
				dialed = address
				return nil, errors.New("the test dial stops here")
			},
		})
		_, err := transport.DialContext(context.Background(), "tcp", form.address)
		if form.public != (dialed != "") {
			t.Errorf("%s: dialed %q (%v), want dialed = %v", form.address, dialed, err, form.public)
		}
	}
}

// The address connect() is given is checked too, so an answer that changes after the check reaches no private host.
func TestTheRestrictedDialerRefusesAPrivateAddressAtConnect(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if _, err := restrictedDialer(false).DialContext(context.Background(), "tcp", listener.Addr().String()); !errors.Is(err, ErrNonPublicAddress) {
		t.Fatalf("dial %s = %v, want ErrNonPublicAddress", listener.Addr(), err)
	}
	connection, err := restrictedDialer(true).DialContext(context.Background(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("the allow-private dialer could not reach the listener: %v", err)
	}
	connection.Close()
	// No test dials a public host, so ask the check itself: refusing these would stop every delivery.
	for _, public := range []string{"93.184.216.34:443", "[2606:2800:220:1::248]:443"} {
		if err := restrictedDialer(false).Control("tcp", public, nil); err != nil {
			t.Errorf("the check at connect refused the public %s: %v", public, err)
		}
	}
}

func TestRestrictedTransportAllowsPrivateOnlyWithExplicitOverride(t *testing.T) {
	resolver := &staticResolver{addresses: []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}}
	clientSide, serverSide := net.Pipe()
	defer serverSide.Close()
	var dialedAddress string
	transport := NewRestrictedTransportWithOptions(RestrictedTransportOptions{
		AllowPrivate: true,
		Resolver:     resolver,
		DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
			dialedAddress = address
			return clientSide, nil
		},
	})
	connection, err := transport.DialContext(context.Background(), "tcp", "private.example:8545")
	if err != nil {
		t.Fatalf("allow-private dial: %v", err)
	}
	defer connection.Close()
	if dialedAddress != "127.0.0.1:8545" {
		t.Fatalf("dialed address = %q", dialedAddress)
	}
}

type redirectRoundTripper struct {
	calls atomic.Int64
}

func (r *redirectRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return &http.Response{
		StatusCode: http.StatusFound,
		Header: http.Header{
			"Location": {"https://redirect.example.test/next"},
		},
		Body: io.NopCloser(strings.NewReader("redirect")),
	}, nil
}

func TestRefuseRedirectExposesSentinelAndStopsBeforeSecondRequest(t *testing.T) {
	transport := &redirectRoundTripper{}
	client := &http.Client{Transport: transport, CheckRedirect: RefuseRedirect}
	err := closed(client.Get("https://public.example.test/api"))
	if !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("redirect error = %v, want ErrRedirectRefused", err)
	}
	if transport.calls.Load() != 1 {
		t.Fatalf("redirect caused %d requests, want 1", transport.calls.Load())
	}
}
