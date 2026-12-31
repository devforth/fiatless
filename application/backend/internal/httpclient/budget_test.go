package httpclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A body is counted as it arrives: exactly what is left reads, a byte more is refused by the budget's own error,
// and a call marked as read a value at a time is not counted.
func TestABudgetedBodyReadsWhatIsLeftAndNoMore(t *testing.T) {
	const size = 1 << 16
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", size))
	}))
	t.Cleanup(server.Close)
	client := &http.Client{Transport: NewRateLimitedTransport(0, nil)}
	read := func(ctx context.Context) error {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		defer func() { _ = response.Body.Close() }()
		_, err = io.ReadAll(response.Body)
		return err
	}

	exact := WithReadBudget(context.Background(), size)
	if err := read(exact); err != nil || ReadBudgetOf(exact).Remaining() != 0 {
		t.Fatalf("a body of exactly the %d bytes left = %v, %d left", size, err, ReadBudgetOf(exact).Remaining())
	}
	if err := read(WithReadBudget(context.Background(), size-1)); !errors.Is(err, ErrOverReadBudget) {
		t.Fatalf("a body one byte past what was left = %v, want the budget's refusal", err)
	}
	if err := read(Unbudgeted(WithReadBudget(context.Background(), 1))); err != nil {
		t.Fatalf("a call read a value at a time was counted: %v", err)
	}
}

// The bytes past the budget are lost, so a body that refused once refuses every later read, even one that would fit.
func TestABudgetedBodyThatRefusedOnceRefusesEveryLaterRead(t *testing.T) {
	budget := ReadBudgetOf(WithReadBudget(context.Background(), 4))
	body := &budgetedBody{ReadCloser: io.NopCloser(strings.NewReader("refused, then fits")), budget: budget}
	for _, size := range []int{5, 1} {
		if n, err := body.Read(make([]byte, size)); n != 0 || !errors.Is(err, ErrOverReadBudget) {
			t.Fatalf("a read of %d bytes, %d left = %d bytes, %v; want the budget's refusal", size, budget.Remaining(), n, err)
		}
	}
}
