package tronscan

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Tronscan answers 404 to //api/block and /api/api/block, so a base written with a trailing slash or /api read nothing.
func TestABaseWithATrailingSlashOrApiStillReadsTronscan(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/block" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"number":7}]}`))
	}))
	defer server.Close()
	for _, base := range []string{server.URL, server.URL + "/", server.URL + "//", server.URL + "/api",
		server.URL + "/api/", " " + server.URL + "/ "} {
		if tip, err := NewClient(base, "", 0, nil).LatestBlock(context.Background()); err != nil || tip != 7 {
			t.Errorf("base %q: tip %d, err %v; want block 7 from /api/block", base, tip, err)
		}
	}
}
