package chains

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
	"fiatless/internal/testutil"
)

// Each failed read of the history task names Tronscan by setting, host and HTTP status, never by its URL or key, in a
// WARN line and the job's last_error, and spends no attempt. It fails no task cycle either: an outage clears by itself,
// so it must not take /readyz, and with it every network's API, out of rotation.
func TestTheTronHistoryTaskNamesAFailingTronscan(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}))
	t.Cleanup(index.Close)
	chain, err := provisionTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference),
		map[string]string{
			"TRONSCAN_BASE_URL": index.URL + "/path-secret?apikey=query-secret", "TRONSCAN_API_KEY": "key-secret",
		})
	if err != nil {
		t.Fatalf("provision testnet Tron: %v", err)
	}
	// The treasury's own walk is queued at provisioning, so the first cycle reads Tronscan's tip.
	if err := chain.bundle.HistoryTask().Do(context.Background()); err != nil {
		t.Fatalf("a failing Tronscan failed the history task cycle: %v", err)
	}
	const named = `the Tronscan request to TRONSCAN_BASE_URL (host "127.0.0.1") failed; check that setting and ` +
		`TRONSCAN_API_KEY; Tronscan answered HTTP 502 for /api/block`
	logged := logs.String()
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "code=history_tron_provider_unavailable") ||
		!strings.Contains(logged, `HTTP 502 for /api/block`) {
		t.Fatalf("a failing Tronscan was logged as %q, want a WARN line with the code and %q", logged, named)
	}
	for _, secret := range []string{"key-secret", "path-secret", "query-secret"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("the log quotes %s: %q", secret, logged)
		}
	}
	var job struct {
		Status       string
		AttemptCount int
		LastError    string
	}
	if err := db.Raw(`SELECT status, attempt_count, last_error FROM history_backfill_jobs WHERE blockchain_id = ?`,
		chain.bundle.NetworkID()).Scan(&job).Error; err != nil {
		t.Fatalf("read the treasury's history job: %v", err)
	}
	if job.Status != "retry" || job.AttemptCount != 0 ||
		job.LastError != "history backfill failed with code history_tron_provider_unavailable: "+named {
		t.Fatalf("the job after a failing Tronscan is %+v, want a retry that spent no attempt and names %q", job, named)
	}
}

func TestADisabledTronRuntimeIsRefusedAndComposesNothing(t *testing.T) {
	chain := &tronChain{cfg: tronConfig{Mode: config.ModeTestnet}}
	err := chain.Provision(context.Background())
	if err == nil {
		t.Fatal("a Tron chain started with no ingestion path at all")
	}
	if !strings.Contains(err.Error(), "TRON_CANONICAL_ENABLED") {
		t.Fatalf("refused with %q, which does not name the setting to change", err)
	}
	if chain.bundle != nil {
		t.Fatal("a disabled Tron runtime composed a bundle")
	}
}

func TestTronCanonicalRuntimeRefusesWithoutANode(t *testing.T) {
	chain := &tronChain{cfg: tronConfig{
		Mode:      config.ModeTestnet,
		Canonical: tronruntime.Config{Enabled: true},
	}}
	err := chain.Provision(context.Background())
	if err == nil || !strings.Contains(err.Error(), "initialized node client") {
		t.Fatalf("enabled Tron runtime without a node = %v", err)
	}
	if chain.bundle != nil {
		t.Fatal("a failed provision left a bundle behind")
	}
}

func TestAnUnprovisionedTronBundleSchedulesNothing(t *testing.T) {
	canonical := &tronChain{
		cfg:    tronConfig{Mode: config.ModeTestnet},
		bundle: &tronruntime.Bundle{},
	}
	if scheduled := canonical.Tasks(); len(scheduled) != 0 {
		t.Fatalf("an unprovisioned Tron bundle scheduled %d task(s): %v",
			len(scheduled), taskNames(canonical))
	}
}

func TestTronCanonicalReferenceMatchesTheProcessMode(t *testing.T) {
	testnet := &tronChain{cfg: tronConfig{Mode: config.ModeTestnet}}
	if got := testnet.canonicalReference(); got != tronruntime.NileReference {
		t.Fatalf("testnet reference = %q, want %q", got, tronruntime.NileReference)
	}
	mainnet := &tronChain{cfg: tronConfig{Mode: config.ModeMainnet}}
	if got := mainnet.canonicalReference(); got != tronruntime.MainnetReference {
		t.Fatalf("mainnet reference = %q, want %q", got, tronruntime.MainnetReference)
	}
	if tronruntime.MainnetReference == tronruntime.NileReference {
		t.Fatal("mainnet and testnet share a CAIP-2 reference")
	}
}
