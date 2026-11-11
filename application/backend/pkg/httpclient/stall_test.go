package httpclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Answers in chunks gap apart, after waiting first before its headers.
func drippingServer(t *testing.T, first, gap time.Duration, chunks int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(first):
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
		for range chunks {
			_, _ = w.Write([]byte("0123456789"))
			w.(http.Flusher).Flush()
			select {
			case <-time.After(gap):
			case <-r.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func readWhole(ctx context.Context, client *http.Client, url string) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	return len(body), err
}

// A body that keeps arriving runs past the idle time many times over; one that stops, before its headers or
// midway, ends at the idle time by name; the caller's deadline still ends a body that keeps arriving.
func TestAnAnswerThatKeepsArrivingIsReadAndOneThatStallsIsStopped(t *testing.T) {
	client := &http.Client{Transport: StallTransport{Idle: 200 * time.Millisecond}}

	started := time.Now()
	read, err := readWhole(context.Background(), client, drippingServer(t, 100*time.Millisecond, 100*time.Millisecond, 12).URL)
	if err != nil || read != 120 {
		t.Fatalf("a body arriving for %s, never 200 ms apart = %d bytes, %v", time.Since(started), read, err)
	}

	for name, server := range map[string]*httptest.Server{
		"before its headers": drippingServer(t, time.Hour, 0, 1),
		"midway":             drippingServer(t, 0, time.Hour, 2),
	} {
		started := time.Now()
		_, err := readWhole(context.Background(), client, server.URL)
		if !errors.Is(err, ErrStalled) || errors.Is(err, context.Canceled) || time.Since(started) > 2*time.Second {
			t.Fatalf("an answer that stalled %s = %v after %s, want it stopped by name, not as a shutdown", name,
				err, time.Since(started))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err = readWhole(ctx, client, drippingServer(t, 0, 100*time.Millisecond, 100).URL)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrStalled) {
		t.Fatalf("a body still arriving at the caller's deadline = %v, want the deadline", err)
	}
}
