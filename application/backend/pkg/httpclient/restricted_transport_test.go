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
	transport := NewRestrictedTransportWithOptions(RestrictedTransportOptions{
		Resolver: resolver,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			dialCalls.Add(1)
			return nil, errors.New("deterministic test dial failure")
		},
	})
	for range 2 {
		if _, err := transport.DialContext(context.Background(), "tcp", "public.example:443"); err == nil {
			t.Fatal("deterministic dial failure returned nil")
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
	_, err := client.Get("https://public.example.test/api")
	if !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("redirect error = %v, want ErrRedirectRefused", err)
	}
	if transport.calls.Load() != 1 {
		t.Fatalf("redirect caused %d requests, want 1", transport.calls.Load())
	}
}
