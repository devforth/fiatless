package httpclient

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDoShowsTheEndpointAsSchemeAndHostOnly(t *testing.T) {
	request, err := http.NewRequest(http.MethodPost,
		"http://user:pass@127.0.0.1:1/path-key-7f1c/?api-key=query-key-91ab", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	err = closed(Do(&http.Client{Transport: NewTransport()}, request))
	var transport *url.Error
	if err == nil || !errors.As(err, &transport) {
		t.Fatalf("a closed port = %v, want the transport's error, its chain kept", err)
	}
	for _, secret := range []string{"path-key-7f1c", "query-key-91ab", "user", "pass"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("the error shows %q: %v", secret, err)
		}
	}
	if !strings.Contains(err.Error(), `"http://127.0.0.1:1"`) {
		t.Fatalf("the error = %v, want the endpoint's scheme and host", err)
	}
}

func TestRedactURLsKeepsSchemeAndHostOfEveryURL(t *testing.T) {
	got := RedactURLs(`Get "https://[::1]:8545/k1?x=k2": EOF; then Post "http://node.example/k3(k5)'k6" and http://%zz/k4`)
	want := `Get "https://[::1]:8545": EOF; then Post "http://node.example" and <endpoint>`
	if got != want {
		t.Fatalf("RedactURLs = %q, want %q", got, want)
	}
	plain := errors.New("no endpoint here")
	if Redact(plain) != plain || Redact(nil) != nil {
		t.Fatal("an error with no URL must come back as it is")
	}
}

func TestDoRefusesEveryRedirect(t *testing.T) {
	var followed atomic.Int64
	internal := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer internal.Close()
	for _, location := range []string{internal.URL + "/metadata", "/same-host"} {
		var asked atomic.Int64
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if asked.Add(1) > 1 {
				followed.Add(1)
			}
			http.Redirect(w, r, location, http.StatusTemporaryRedirect)
		}))
		request, err := http.NewRequest(http.MethodPost, provider.URL+"/key-in-path", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		// A client built with Go's default policy, which would follow ten.
		err = closed(Do(&http.Client{}, request))
		provider.Close()
		if !errors.Is(err, ErrRedirectRefused) || strings.Contains(err.Error(), "key-in-path") {
			t.Fatalf("a redirect to %s = %v, want it refused by name with no key shown", location, err)
		}
	}
	if followed.Load() != 0 {
		t.Fatalf("%d redirects were followed", followed.Load())
	}
}

func TestCeilingRefusesTheByteAfterItsLimit(t *testing.T) {
	read, err := io.ReadAll(Ceiling(io.NopCloser(strings.NewReader("12345")), 5))
	if err != nil || string(read) != "12345" {
		t.Fatalf("a body at the limit = %q, %v", read, err)
	}
	read, err = io.ReadAll(Ceiling(io.NopCloser(strings.NewReader("123456")), 5))
	if !errors.Is(err, ErrResponseTooLarge) || len(read) != 5 {
		t.Fatalf("a body one past the limit = %q, %v; want ErrResponseTooLarge after 5 bytes", read, err)
	}
}

func TestStreamedIsOnlyAnUnbudgetedCall(t *testing.T) {
	if Streamed(context.Background()) || Streamed(WithReadBudget(context.Background(), 1)) ||
		!Streamed(Unbudgeted(context.Background())) {
		t.Fatal("Streamed must hold for an Unbudgeted call alone")
	}
}

// net/http would hold a header up to 10 MiB per response.
func TestAResponseHeaderPastTheLimitIsRefused(t *testing.T) {
	for _, size := range []int{MaxResponseHeaderBytes / 2, MaxResponseHeaderBytes * 2} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Padding", strings.Repeat("a", size))
		}))
		err := closed(Do(&http.Client{Transport: NewTransport()}, mustRequest(t, server.URL)))
		server.Close()
		if refused := err != nil && strings.Contains(err.Error(), "header"); refused != (size > MaxResponseHeaderBytes) {
			t.Fatalf("a %d-byte header = %v", size, err)
		}
	}
}

func mustRequest(t *testing.T, target string) *http.Request {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// mempool.space answers 429 to most requests that carry the name net/http sends over HTTP/2.
func TestDoNeverSendsGosOwnName(t *testing.T) {
	var got string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.UserAgent() }))
	defer server.Close()
	for _, own := range []string{"", "the-callers-own/2"} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if own != "" {
			request.Header.Set("User-Agent", own)
		}
		response, err := Do(server.Client(), request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if want := cmp.Or(own, userAgent); got != want || got == "" || strings.HasPrefix(got, "Go-http-client") {
			t.Errorf("a request naming itself %q was sent as %q, want %q", own, got, want)
		}
	}
}
