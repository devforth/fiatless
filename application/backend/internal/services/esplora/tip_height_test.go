package esplora

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The tip height a page took the place of is named by the answer's size alone: the page can quote the keyed path.
func TestAPageForTheTipHeightNeverReachesTheError(t *testing.T) {
	page := "Cannot GET /api/SECRETKEY/blocks/tip/height " + strings.Repeat("x", 900)
	for body, want := range map[string]string{
		"870123\n": "",
		page:       fmt.Sprintf("an answer of %d bytes is no block height", len(page)),
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, body)
		}))
		height, err := NewClient(server.URL, 0, nil).TipHeight(context.Background())
		server.Close()
		if want == "" {
			if err != nil || height != 870123 {
				t.Errorf("a plain height read as %d, %v", height, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "SECRETKEY") {
			t.Errorf("a page read as %d, %.200v, want %q without the page", height, err, want)
		}
	}
}

// A refusal is named by its code: its status text is the index's own, of any size, and can quote the keyed path.
func TestAStatusTextNeverReachesTheError(t *testing.T) {
	server := httptest.NewServer(testutil.AnswerStatusText("see /api/SECRETKEY/ " + strings.Repeat("x", 1<<12)))
	defer server.Close()
	_, err := NewClient(server.URL, 0, nil).TipHeight(context.Background())
	if err == nil || !strings.HasSuffix(err.Error(), "HTTP 503") {
		t.Fatalf("TipHeight = %.300v, want the code without its text", err)
	}
}
