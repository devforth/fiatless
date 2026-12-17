package ops

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// As the enrollment pass leaves a treasury no history can certify: failed, and not retryable.
func seedUncertifiableTreasury(t *testing.T, db *gorm.DB, networkID uuid.UUID) (uuid.UUID, string) {
	t.Helper()
	metaID := uuid.New()
	address := "treasury-" + metaID.String()
	testutil.SeedCustodyRoot(t, db, metaID, networkID, address)
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: uuid.New(), Address: address, MetaID: metaID, DerivationIndex: 0, DerivationPath: "m/44'/60'/0'/0/0",
	}).Error; err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, db, `
		UPDATE wallet_meta SET history_sync_status = 'failed', history_sync_failure_code = ?,
		       history_sync_failure_message = 'cannot certify'
		 WHERE id = ?`, historybackfill.MainWalletUncertifiableCode, metaID)
	return metaID, address
}

func historyOutput(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var output bytes.Buffer
	if err := Run(context.Background(), db, Dependencies{}, &output, []string{"history"}); err != nil {
		t.Fatalf("history command: %v", err)
	}
	return output.String()
}

// A correctly launched EVM treasury is uncertifiable by design: its next step is the Count, not history-resume.
func TestHistoryGivesAnUncertifiableTreasuryTheCountStep(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID := seedHistoryOpsNetwork(t, db)
	treasury, address := seedUncertifiableTreasury(t, db, networkID)

	output := historyOutput(t, db)
	for _, want := range []string{"1 treasury(ies) whose history the network cannot prove",
		"History Net  " + address + "  (main wallet " + treasury.String() + ")", "The first Count sets",
		"open Networks, then the network", "press\nStart counting"} {
		if !strings.Contains(output, want) {
			t.Fatalf("history does not say %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "need an operator decision") || strings.Contains(output, "history-resume -wallet") {
		t.Fatalf("history sends a correctly launched treasury to history-resume:\n%s", output)
	}

	failed := seedHistoryOpsWallet(t, db, networkID, "failed")
	output = historyOutput(t, db)
	_, decisions, found := strings.Cut(output, "1 wallet(s) need an operator decision:")
	if !found || !strings.Contains(decisions, failed.String()) || strings.Contains(decisions, treasury.String()) ||
		!strings.Contains(decisions, "history-resume -wallet") {
		t.Fatalf("history mixes the treasury into the wallets that need a decision:\n%s", output)
	}
}
