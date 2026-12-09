package core_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// Kept outside the database: after a point-in-time restore the highest index these lines show is the number
// recovery-index-floor needs, so no address handed out after the recovery point is handed out again.
func TestEveryIssuedDepositAddressIsLoggedWithItsIndex(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedBlockchains(t, db, 1)[0]
	mainAddress := "logged-main-" + uuid.NewString()
	testutil.BindTreasury(t, db, blockchainID, mainAddress)
	manager := newManager(repositories.NewRepositories(db), blockchainID, func(index uint32) string {
		if index == 0 {
			return mainAddress
		}
		return fmt.Sprintf("logged-deposit-%d-%s", index, blockchainID)
	})
	if err := manager.Init(); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for range 2 {
		if _, err := createWallet(db, manager, uuid.New()); err != nil {
			t.Fatal(err)
		}
	}
	for _, index := range []string{"1", "2"} {
		if want := fmt.Sprintf(`msg="deposit address issued" blockchain_id=%s index=%s `, blockchainID, index); !strings.Contains(logged.String(), want) {
			t.Fatalf("no %q line in:\n%s", want, logged.String())
		}
	}
}
