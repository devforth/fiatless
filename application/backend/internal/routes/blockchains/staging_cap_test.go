package blockchains

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apperr"
	evmprovisioning "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

const capFirstChainID = int64(20000)

func stageDirectly(t *testing.T, db *gorm.DB, chainID int64) {
	t.Helper()
	prepared, err := prepareDynamicEVMCreate(validDynamicEVMRequest(chainID), dynamicProfileCatalog(t, chainID, ""), "testnet")
	if err != nil {
		t.Fatal(err)
	}
	if err := evmprovisioning.StageDynamic(context.Background(), db, prepared.DynamicNetwork, "operator:test"); err != nil {
		t.Fatalf("stage eip155:%d: %v", chainID, err)
	}
}

// The handler runs as the role the backend has.
func runtimeStagingHandler(t *testing.T, db *gorm.DB, chainID int64, nodeChainIDHex string) *Handler {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := runtime.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	node := rpcChainIDServer(t, nodeChainIDHex, 0)
	t.Cleanup(node.Close)
	return NewHandler(repositories.NewRepositories(runtime), dynamicProfileCatalog(t, chainID, node.URL), stagingAdmissionTimeout, config.ModeTestnet)
}

func capRequest(t *testing.T, chainID int64) *http.Request {
	body, _ := json.Marshal(validDynamicEVMRequest(chainID))
	request := httptest.NewRequest(http.MethodPost, "/api/v1/networks", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	return testutil.AsAPIKey(t, request, "console")
}

var capRefusal = fmt.Sprintf(
	"Dynamic EVM network limit reached: a restart admits at most %d; deactivate one first", config.DynamicEVMMaxNetworks)

// A restart admits no dynamic network past the cap, so the door refuses one more instead of staging it.
func TestCreateEVMChainRouteRefusesANetworkPastTheCap(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	for index := range config.DynamicEVMMaxNetworks {
		stageDirectly(t, db, capFirstChainID+int64(index))
	}

	status, body := postBlockchain(t, runtimeStagingHandler(t, db, 137, "0x89"), validDynamicEVMRequest(137))
	if status != http.StatusConflict || errorMessage(body) != capRefusal {
		t.Fatalf("a network past the cap = %d %v, want 409 %q", status, body, capRefusal)
	}
	for table, count := range aggregateRowCounts(t, db, 137) {
		if count != 0 {
			t.Fatalf("%s rows for the refused network = %d, want 0", table, count)
		}
	}

	// Saving a staged network again is not one more.
	status, body = postBlockchain(t, runtimeStagingHandler(t, db, capFirstChainID, fmt.Sprintf("0x%x", capFirstChainID)),
		validDynamicEVMRequest(capFirstChainID))
	if status != http.StatusAccepted {
		t.Fatalf("replaying a staged network at the cap = %d %v, want 202", status, body)
	}

	execOwner(t, db, `UPDATE chains SET is_active = false WHERE code = ?`, fmt.Sprintf("evm-%d", capFirstChainID+1))
	status, body = postBlockchain(t, runtimeStagingHandler(t, db, 137, "0x89"), validDynamicEVMRequest(137))
	if status != http.StatusAccepted {
		t.Fatalf("a network once another is deactivated = %d %v, want 202", status, body)
	}
}

// Two stagings cannot each see room under the cap: the second waits until the first commits.
func TestConcurrentStagingsCannotBothTakeTheLastPlace(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	for index := range config.DynamicEVMMaxNetworks - 1 {
		stageDirectly(t, db, capFirstChainID+int64(index))
	}
	last, err := prepareDynamicEVMCreate(validDynamicEVMRequest(capFirstChainID+99),
		dynamicProfileCatalog(t, capFirstChainID+99, ""), "testnet")
	if err != nil {
		t.Fatal(err)
	}
	handler := runtimeStagingHandler(t, db, 137, "0x89")

	// The first staging has taken the last place and not committed yet.
	holder := db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	if err := evmprovisioning.StageDynamic(context.Background(), holder, last.DynamicNetwork, "operator:test"); err != nil {
		t.Fatal(err)
	}

	done := make(chan *httptest.ResponseRecorder, 1)
	request := capRequest(t, 137)
	go func() {
		recorder := httptest.NewRecorder()
		apperr.Wrap(handler.CreateEVMChain)(recorder, request)
		done <- recorder
	}()
	if !awaitAdvisoryWait(db) {
		holder.Rollback()
		t.Fatal("the second staging did not wait for the first, so both saw room under the cap")
	}
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	recorder := <-done
	var body map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &body)
	if recorder.Code != http.StatusConflict || errorMessage(body) != capRefusal {
		t.Fatalf("the second staging = %d %v, want 409 %q", recorder.Code, body, capRefusal)
	}
}

// pg_locks, not pg_stat_activity: the owner cannot see the runtime role's wait events.
func awaitAdvisoryWait(db *gorm.DB) bool {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var waiting int64
		if db.Raw(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting).Error == nil &&
			waiting > 0 {
			return true
		}
	}
	return false
}

func execOwner(t *testing.T, db *gorm.DB, statement string, args ...any) {
	t.Helper()
	if err := db.Exec(statement, args...).Error; err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}
