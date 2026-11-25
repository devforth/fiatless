package repositories_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"fiatless/internal/evmsweep"
	"fiatless/internal/routes"
	"fiatless/internal/routes/sweeps"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"gorm.io/gorm"
)

type viewedSweepCase struct {
	ID          string  `json:"id"`
	NetworkID   string  `json:"network_id"`
	ChainName   string  `json:"chain_name"`
	LegID       string  `json:"leg_id"`
	LegKind     string  `json:"leg_kind"`
	Symbol      string  `json:"symbol"`
	Reason      string  `json:"reason"`
	LastCode    *string `json:"last_code"`
	RequestedAt string  `json:"attention_requested_at"`
	AgeSeconds  int64   `json:"age_seconds"`
}

// viewSweepCases reads the console's route as the API process's role.
func viewSweepCases(t *testing.T, db *gorm.DB) (string, []viewedSweepCase, int64) {
	t.Helper()
	var raw string
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		router := routes.NewRouter()
		sweeps.NewHandler(runtime, nil, nil).Register(router)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/sweeps/cases", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("status %d: %s", response.Code, response.Body.String())
		}
		raw = response.Body.String()
	})
	var body struct {
		Cases []viewedSweepCase `json:"cases"`
		Total *int64            `json:"total"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil || body.Cases == nil || body.Total == nil {
		t.Fatalf("not a case list: %v %s", err, raw)
	}
	return raw, body.Cases, *body.Total
}

// The console passes on only the fields it lists; a renamed one here would reach every case reader as null.
func requireTheConsoleListsEveryField(t *testing.T, raw string) {
	t.Helper()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "api", "sweeps.ts"))
	if err != nil {
		t.Fatalf("read the console's sweep door: %v", err)
	}
	block := regexp.MustCompile(`(?s)const SWEEP_CASE_FIELDS = \[(.*?)\] as const;`).FindSubmatch(source)
	if block == nil {
		t.Fatal("api/sweeps.ts no longer lists SWEEP_CASE_FIELDS as a literal")
	}
	var listed []string
	for _, name := range regexp.MustCompile(`"([a-z_]+)"`).FindAllSubmatch(block[1], -1) {
		listed = append(listed, string(name[1]))
	}
	var body struct {
		Cases []map[string]json.RawMessage `json:"cases"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil || len(body.Cases) == 0 {
		t.Fatalf("no case to compare: %v %s", err, raw)
	}
	var sent []string
	for name := range body.Cases[0] {
		sent = append(sent, name)
	}
	sort.Strings(listed)
	sort.Strings(sent)
	if !slices.Equal(listed, sent) {
		t.Fatalf("the route sends %v, the console passes on %v", sent, listed)
	}
}

func sweepCaseText(t *testing.T, db *gorm.DB, query string, args ...any) string {
	t.Helper()
	var value string
	if err := db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatal(err)
	}
	return value
}

func TestTheSweepCaseViewListsEachCaseInAttentionWithNoAddress(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		arrange  func(*testing.T, preparedFixture, evmsweep.PreparedSweepAttempt)
		reason   string
		lastCode string
	}{
		"its reconciliation ran out of attempts": {
			arrange:  escalateSweepByRefusedResends,
			reason:   "reconciliation_attempts_exhausted",
			lastCode: "reconciliation_send_ambiguous",
		},
		"no block takes it at its fee": {
			arrange: func(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
				signed := signedSweepLeg(t, prepared)
				reconcileAsRuntime(t, fixture, &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, 1)})
			},
			reason:   legFeeAttentionCode,
			lastCode: legFeeAttentionCode,
		},
		"another transaction took its nonce": {
			arrange: func(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
				hashes := deepenSweepConfirmations(t, fixture, 2, fixture.block.Position+1)
				reconcileAsRuntime(t, fixture, &recoveryNode{noncesAt: map[common.Hash]uint64{
					hashes[fixture.block.Position]:   prepared.Nonce,
					hashes[fixture.block.Position+1]: prepared.Nonce + 1,
				}})
			},
			reason:   legNonceConsumedCode,
			lastCode: legNonceConsumedCode,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var fixture preparedFixture
			var prepared evmsweep.PreparedSweepAttempt
			if tc.reason == "reconciliation_attempts_exhausted" {
				fixture, prepared = driveSweepToReconciliation(t)
			} else {
				fixture, prepared, _ = evictionFixture(t)
			}
			tc.arrange(t, fixture, prepared)
			caseID := sweepCaseText(t, fixture.db, `
				SELECT id::text FROM evm_sweep_reconciliation_cases
				 WHERE evm_sweep_leg_execution_id = ? AND status = 'operator_attention'`, prepared.ExecutionID)

			raw, cases, total := viewSweepCases(t, fixture.db)
			if len(cases) != 1 || total != 1 {
				t.Fatalf("listed %d of %d cases, want the one in attention: %s", len(cases), total, raw)
			}
			got := cases[0]
			want := viewedSweepCase{
				ID: caseID, NetworkID: fixture.asset.BlockchainID.String(),
				ChainName: sweepCaseText(t, fixture.db, `SELECT name FROM blockchains WHERE id = ?`,
					fixture.asset.BlockchainID),
				LegID: prepared.ExecutionID.String(), LegKind: "native_transfer",
				Symbol: sweepCaseText(t, fixture.db, `
					SELECT coin.symbol FROM chain_assets AS asset JOIN coins AS coin ON coin.id = asset.coin_id
					 WHERE asset.id = ?`, fixture.asset.NativeAssetID),
				Reason: tc.reason,
			}
			if got.LastCode == nil || *got.LastCode != tc.lastCode || got.RequestedAt == "" ||
				got.AgeSeconds < 0 || got.AgeSeconds > 600 {
				t.Fatalf("the case reads %+v, want last code %s and an age in seconds", got, tc.lastCode)
			}
			got.LastCode, got.RequestedAt, got.AgeSeconds = nil, "", 0
			if got != want {
				t.Fatalf("the case reads %+v, want %+v", got, want)
			}
			for _, secret := range []string{*fixture.wallet.Address, sweepTreasuryAddress, prepared.TxHash} {
				if strings.Contains(strings.ToLower(raw), strings.ToLower(strings.TrimPrefix(secret, "0x"))) {
					t.Fatalf("the view carries %s: %s", secret, raw)
				}
			}
			requireTheConsoleListsEveryField(t, raw)
		})
	}
}

// A case still being worked, and one a landing resolved, need nobody.
func TestTheSweepCaseViewLeavesOutCasesNoPersonNeeds(t *testing.T) {
	t.Parallel()
	t.Run("still retrying", func(t *testing.T) {
		fixture, _ := driveSweepToReconciliation(t)
		if raw, cases, total := viewSweepCases(t, fixture.db); len(cases) != 0 || total != 0 {
			t.Fatalf("a case being worked is listed: %s", raw)
		}
	})
	t.Run("resolved by its own landing", func(t *testing.T) {
		fixture, prepared := driveSweepToReconciliation(t)
		escalateSweepByRefusedResends(t, fixture, prepared)
		seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")
		reconcileAsRuntime(t, fixture, &recoveryNode{pending: prepared.Nonce + 1})
		if state := loadRecoveredSweep(t, fixture, prepared); state.CaseStatus != "resolved" || state.Attention == nil {
			t.Fatalf("the fixture is not a resolved case that kept its attention evidence: %+v", state)
		}
		if raw, cases, total := viewSweepCases(t, fixture.db); len(cases) != 0 || total != 0 {
			t.Fatalf("a resolved case is listed: %s", raw)
		}
	})
}
