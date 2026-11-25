package chains

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/testutil"
)

const (
	tronMainnetGenesis = "00000000000000001ebf88508a03865c71d452e25f4d51194196a1d22b6653dc"
	tronNileGenesis    = "0000000000000000d698d4192c56cb6be724a558448e2684802de4d6cd8690dc"
)

// A Tronscan set by hand whose genesis is another network's would complete walks against the wrong chain, so history
// is left out, named on /readyz without the URL or key; this network's genesis, or no proof either way, composes it.
func TestATronscanOfAnotherNetworkLeavesTronHistoryOutByName(t *testing.T) {
	t.Parallel()
	answering := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/path-secret/api/block" || r.URL.Query().Get("number") != "0" {
				http.Error(w, `{"message":"unexpected"}`, http.StatusNotFound)
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	for name, tc := range map[string]struct {
		index    http.HandlerFunc
		composed bool
	}{
		"another network's genesis": {answering(http.StatusOK, `{"data":[{"number":0,"hash":"`+tronMainnetGenesis+`"}]}`), false},
		"this network's genesis":    {answering(http.StatusOK, `{"data":[{"number":0,"hash":"`+tronNileGenesis+`"}]}`), true},
		"no answer":                 {answering(http.StatusBadGateway, `upstream unavailable`), true},
		"no genesis listed":         {answering(http.StatusOK, `{"data":[]}`), true},
		"a row with no number":      {answering(http.StatusOK, `{"data":[{"hash":"`+tronMainnetGenesis+`"}]}`), true},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			index := httptest.NewServer(tc.index)
			t.Cleanup(index.Close)
			chain, err := provisionTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference),
				map[string]string{"TRONSCAN_BASE_URL": index.URL + "/path-secret", "TRONSCAN_API_KEY": "key-secret"})
			if err != nil {
				t.Fatalf("provision testnet Tron: %v", err)
			}
			t.Cleanup(func() { _ = chain.Close() })
			gaps := strings.Join(chain.CoverageGaps(), "; ")
			if composed := chain.bundle.HistoryTask() != nil; composed != tc.composed {
				t.Fatalf("history composed = %v, want %v (gaps %q)", composed, tc.composed, gaps)
			}
			if tc.composed {
				if strings.Contains(gaps, "TRONSCAN_BASE_URL") {
					t.Fatalf("a composed history lane is named as a gap: %q", gaps)
				}
				return
			}
			if !strings.Contains(gaps, "Tronscan at TRONSCAN_BASE_URL serves another network") ||
				!strings.Contains(gaps, "ends 2b6653dc") || !strings.Contains(gaps, "ends cd8690dc") ||
				!strings.Contains(gaps, "recreate the api with the new environment") {
				t.Fatalf("/readyz names %q, want the setting, both genesis blocks and the next step", gaps)
			}
			for _, secret := range []string{"127.0.0.1", "path-secret", "key-secret"} {
				if strings.Contains(gaps, secret) {
					t.Fatalf("the gap quotes %s: %q", secret, gaps)
				}
			}
		})
	}
}

// On by default, the sweep lane must not take Tron's deposits down with it: left out, and named on /readyz.
func TestATronSweepLaneWithoutItsHistoryIsLeftOutByNameAndTronStillComposes(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"number":0,"hash":"` + tronMainnetGenesis + `"}]}`))
	}))
	t.Cleanup(index.Close)
	chain, err := provisionTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference), map[string]string{
		"TRONSCAN_BASE_URL": index.URL + "/path-secret", "TRON_SWEEP_ENABLED": "true",
	})
	if err != nil {
		t.Fatalf("a sweep lane without its history took Tron down: %v", err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	skips := strings.Join(chain.SkippedSweeps(), "; ")
	if chain.sweepWorker != nil || chain.bundle == nil || !strings.Contains(skips,
		"network tron:"+tronruntime.NileReference+": TRON_SWEEP_ENABLED=true but Tron wallet history is not composed") {
		t.Fatalf("sweep worker=%v bundle=%v skips %q, want the deposits composed and the lane named",
			chain.sweepWorker != nil, chain.bundle != nil, skips)
	}
	if strings.Contains(skips, "path-secret") || strings.Contains(skips, "127.0.0.1") {
		t.Fatalf("the skip quotes the setting's value: %q", skips)
	}
}
