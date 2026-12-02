package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// The enable-asset line in the launch checklist's section 5, its continuation lines joined.
func checklistEnableLine(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "docs", "runbooks", "mainnet-launch-checklist.md"))
	if err != nil {
		t.Fatalf("read the mainnet launch checklist: %v", err)
	}
	_, section, _ := strings.Cut(string(raw), "\n## 5. ")
	section, _, _ = strings.Cut(section, "\n## ")
	_, line, found := strings.Cut(strings.ReplaceAll(section, "\\\n", " "), "/app/fiatless enable-asset ")
	if !found {
		t.Fatal("section 5 of the checklist has no enable-asset line")
	}
	line, _, _ = strings.Cut(line, "\n")
	return strings.Join(strings.Fields(line), " ")
}

func cliAs(t *testing.T, db *gorm.DB, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = Run(context.Background(), runtime, Dependencies{}, &out, args)
	})
	return out.String(), err
}

// Followed as printed, admit-asset's next step used to enable deposits alone, and nothing turned payouts on later.
func TestAnAssetEnabledWithoutPayoutsCanStillBePaidOut(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coin := tronNetwork(t, db)
	output, err := admitAtTheCLI(t, db, readersOf(testutil.TokenContract{Decimals: 6}, nil), blockchainID, coin, "6")
	if err != nil {
		t.Fatalf("admit-asset: %v\n%s", err, output)
	}
	asset := regexp.MustCompile(`admitted asset ([0-9a-f-]{36})`).FindStringSubmatch(output)
	if asset == nil {
		t.Fatalf("admit-asset printed no chain asset id:\n%s", output)
	}
	_, printed, found := strings.Cut(strings.ReplaceAll(output, "\\\n", " "), "fiatless enable-asset ")
	printed, _, _ = strings.Cut(printed, "\n")
	want := strings.NewReplacer("<blockchain_id>", blockchainID.String(), "<chain_asset_id>", asset[1]).
		Replace(checklistEnableLine(t))
	if !found || strings.Join(strings.Fields(printed), " ") != want {
		t.Fatalf("admit-asset prints\n  %s\nthe checklist runs\n  %s", printed, want)
	}

	// Deposits alone, as the old printed line did.
	enable := []string{"enable-asset", "-chain", blockchainID.String(), "-asset", asset[1], "-deposit",
		"-verified-by", "issuer page", "-operator", "alice", "-reason", "pilot token"}
	if _, err := cliAs(t, db, enable...); err != nil {
		t.Fatalf("enable-asset -deposit: %v", err)
	}
	_, err = cliAs(t, db, append(enable, "-withdraw")...)
	if !errors.Is(err, ErrAssetAlreadyActive) ||
		!strings.Contains(err.Error(), "deposit_enabled=true, withdraw_enabled=false") ||
		!strings.Contains(err.Error(), "enable-asset-withdraw -asset "+asset[1]) {
		t.Fatalf("enable-asset on the active token = %v, want its capabilities and the door named", err)
	}

	door := []string{"enable-asset-withdraw", "-asset", asset[1], "-operator", "alice", "-reason", "payouts too"}
	if out, err := cliAs(t, db, door...); err != nil || !strings.HasPrefix(out, "turned payouts on for asset "+asset[1]) {
		t.Fatalf("enable-asset-withdraw printed %q, %v", out, err)
	}
	var state string
	if err := db.Raw(`SELECT state || ' deposit=' || deposit_enabled || ' withdraw=' || withdraw_enabled ||
	                         ' sweep=' || EXISTS (SELECT 1 FROM chain_sweep_policies AS policy
	                                               WHERE policy.chain_asset_id = asset_state.chain_asset_id)
	                    FROM chain_asset_states AS asset_state WHERE chain_asset_id = ?`, asset[1]).
		Row().Scan(&state); err != nil || state != "active deposit=true withdraw=true sweep=false" {
		t.Fatalf("after the door the asset is %q (%v), want payouts on and nothing else changed", state, err)
	}
	audit := `SELECT string_agg(actor_id || ' | ' || (metadata ->> 'reason') || ' | ' ||
	                            (before_state ->> 'withdraw_enabled') || '>' || (after_state ->> 'withdraw_enabled'), ', ')
	            FROM audit_events WHERE action = 'chain_asset.enable_withdraw' AND target_id = ?`
	const audited = "cli:alice | payouts too | false>true"
	var got string
	if err := db.Raw(audit, asset[1]).Row().Scan(&got); err != nil || got != audited {
		t.Fatalf("the door's audit is %q (%v), want %q", got, err, audited)
	}
	if out, err := cliAs(t, db, door...); err != nil || !strings.Contains(out, "payouts of asset "+asset[1]+
		" were already on; nothing changed") {
		t.Fatalf("a second enable-asset-withdraw printed %q, %v", out, err)
	}
	if err := db.Raw(audit, asset[1]).Row().Scan(&got); err != nil || got != audited {
		t.Fatalf("after a repeat the audit is %q (%v), want only %q", got, err, audited)
	}
	if _, err := cliAs(t, db, "enable-asset-withdraw", "-asset", uuid.NewString(), "-operator", "alice",
		"-reason", "unknown"); !errors.Is(err, ErrAssetNotAdmitted) {
		t.Fatalf("the door on an unknown asset = %v, want ErrAssetNotAdmitted", err)
	}
}

func TestThePayoutDoorRefusesAnAssetThatIsNotActive(t *testing.T) {
	db := testutilDB(t)
	blockchainID, coin := tronNetwork(t, db)
	output, err := admitAtTheCLI(t, db, readersOf(testutil.TokenContract{Decimals: 6}, nil), blockchainID, coin, "6")
	asset := regexp.MustCompile(`admitted asset ([0-9a-f-]{36})`).FindStringSubmatch(output)
	if err != nil || asset == nil {
		t.Fatalf("admit-asset: %v\n%s", err, output)
	}
	_, err = cliAs(t, db, "enable-asset-withdraw", "-asset", asset[1], "-operator", "alice", "-reason", "too early")
	if !errors.Is(err, ErrAssetNotActive) || !strings.Contains(err.Error(), "is pending_validation") {
		t.Fatalf("the payout door on a pending asset = %v, want ErrAssetNotActive naming its state", err)
	}
}
