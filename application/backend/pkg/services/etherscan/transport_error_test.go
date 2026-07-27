package etherscan

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"fiatless/pkg/httpclient"
)

type leakingRoundTripper struct {
	err error
}

type redirectingRoundTripper struct{}

func (redirectingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusFound,
		Header: http.Header{
			"Location": {"http://operator:redirect-secret@127.0.0.1/private?token=secret"},
		},
		Body: io.NopCloser(strings.NewReader("redirect")),
	}, nil
}

func (r leakingRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return nil, errors.New(r.err.Error() + ": " + request.URL.String())
}

func TestTransportErrorsRedactAPIKeyAndRequestURL(t *testing.T) {
	secret := "never-log-this-api-key"
	client := NewClient(
		"https://etherscan.example.test/v2/api", secret, 100,
		leakingRoundTripper{err: errors.New("dial failed")},
	)
	_, err := client.ListNormalTransactions(
		context.Background(), 1, "0x1111111111111111111111111111111111111111",
		0, 10, 1, 100,
	)
	if err == nil {
		t.Fatal("transport failure returned nil")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "etherscan.example.test") {
		t.Fatalf("transport error leaked request URL or key: %v", err)
	}
	var transportErr *TransportError
	if !errors.As(err, &transportErr) {
		t.Fatalf("transport error type = %T, want *TransportError", err)
	}
}

func TestTransportErrorPreservesCancellationClassification(t *testing.T) {
	err := redactedTransportError("txlist", "transport request", context.Canceled)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("redacted cancellation = %v", err)
	}
}

func TestClientRefusesRedirectAndRedactsCredentialTarget(t *testing.T) {
	client := NewClient("https://etherscan.example.test/v2/api", "api-secret", 100, redirectingRoundTripper{})
	_, err := client.ListNormalTransactions(
		context.Background(), 1, "0x1111111111111111111111111111111111111111",
		0, 10, 1, 100,
	)
	if !errors.Is(err, httpclient.ErrRedirectRefused) {
		t.Fatalf("redirect error = %v, want ErrRedirectRefused", err)
	}
	for _, secret := range []string{"operator", "redirect-secret", "127.0.0.1", "token=secret", "api-secret"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("redirect error leaked %q: %v", secret, err)
		}
	}
}
