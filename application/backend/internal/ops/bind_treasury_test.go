package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
)

const (
	// EIP-55's own vectors: one stands for the derived treasury, one for another seed's.
	evmTreasury      = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	otherSeedsEVM    = "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"
	tronTreasury     = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	mistypedTronCopy = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjV7"
)

func derivesFor(network uuid.UUID, binding provisioning.SignerBinding, settings string) TreasuryDeriver {
	check := provisioning.CheckEVMAddress
	if binding.CoinType == 195 {
		check = provisioning.CheckTronAddress
	}
	return func(_ context.Context, id uuid.UUID) (provisioning.DerivedTreasury, error) {
		if id != network {
			return provisioning.DerivedTreasury{}, fmt.Errorf("network %s is not the one this seed serves", id)
		}
		return provisioning.DerivedTreasury{Binding: binding, Settings: settings, Check: check}, nil
	}
}

func ethereumTreasury() provisioning.SignerBinding {
	return provisioning.SignerBinding{Profile: "ethereum-env", DerivationScheme: "bip44", CoinType: 60,
		MainAddress: evmTreasury, MainDerivationPath: "m/44'/60'/0'/0/0"}
}

// As the api runs it: the runtime role, through the terminal's flags.
func bindAtTheCLI(t *testing.T, db *gorm.DB, derive TreasuryDeriver, network uuid.UUID, address string) (string, error) {
	t.Helper()
	var out strings.Builder
	var err error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = Run(context.Background(), runtime, Dependencies{Treasuries: derive}, &out, []string{"bind-treasury", "-network", network.String(),
			"-address", address, "-operator", "alice", "-reason", "mainnet pilot treasury"})
	})
	return out.String(), err
}

func catalogDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := testutilDB(t)
	if err := constants.InitDatabaseData(context.Background(), repositories.NewRepositories(db)); err != nil {
		t.Fatalf("seed the network catalog: %v", err)
	}
	return db
}

func bindingsAndAudits(t *testing.T, db *gorm.DB) (bindings, audits int64) {
	t.Helper()
	if err := db.Raw(`SELECT (SELECT count(*) FROM chain_signer_bindings),
	                         (SELECT count(*) FROM audit_events WHERE action = 'chain_signer_binding.bind')`).
		Row().Scan(&bindings, &audits); err != nil {
		t.Fatal(err)
	}
	return bindings, audits
}

// A well-shaped typo used to commit an immutable row and leave the network out for good.
func TestBindTreasuryBindsOnlyTheAddressTheSeedDerives(t *testing.T) {
	db := catalogDB(t)
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	derive := derivesFor(ethereum, ethereumTreasury(), "ETHEREUM_WALLET_MNEMONIC and ETHEREUM_WALLET_PASSPHRASE")

	for address, says := range map[string]string{
		"0x6aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed": "fails its EIP-55 checksum",
		strings.ToLower(evmTreasury):                 "fails its EIP-55 checksum",
		evmTreasury + " ":                            "is not a 0x-prefixed 20-byte hex address",
		otherSeedsEVM: `ETHEREUM_WALLET_MNEMONIC and ETHEREUM_WALLET_PASSPHRASE derive "` + evmTreasury +
			`" at m/44'/60'/0'/0/0, not the "` + otherSeedsEVM + `" you entered`,
	} {
		_, err := bindAtTheCLI(t, db, derive, ethereum, address)
		if err == nil || !strings.Contains(err.Error(), says) || !strings.Contains(err.Error(), "othing was bound") {
			t.Fatalf("bind %q = %v, want a refusal saying %q and that nothing was bound", address, err, says)
		}
		if address == otherSeedsEVM && !errors.Is(err, ErrTreasuryNotDerived) {
			t.Fatalf("bind another seed's address = %v, want ErrTreasuryNotDerived", err)
		}
		if bindings, audits := bindingsAndAudits(t, db); bindings != 0 || audits != 0 {
			t.Fatalf("a refused bind wrote %d bindings and %d audit rows", bindings, audits)
		}
	}

	out, err := bindAtTheCLI(t, db, derive, ethereum, evmTreasury)
	if err != nil || !strings.HasPrefix(out, "bound the Ethereum (MAINNET) treasury to "+evmTreasury) {
		t.Fatalf("bind the derived treasury printed %q, %v", out, err)
	}
	// The verb every other operator text uses.
	if !strings.Contains(out, "Recreate the api (up -d --force-recreate api) to compose\nthe network if it does not run") {
		t.Fatalf("bind-treasury does not say to recreate the api: %q", out)
	}
	var stored models.ChainSignerBinding
	if err := db.First(&stored, "blockchain_id = ?", ethereum).Error; err != nil {
		t.Fatal(err)
	}
	if stored.SignerProfile != "ethereum-env" || stored.DerivationScheme != "bip44" || stored.CoinType != 60 ||
		stored.MainAddress != evmTreasury || stored.MainDerivationPath != "m/44'/60'/0'/0/0" ||
		stored.CreatedBy != "cli:alice" || stored.ChangeReason != "mainnet pilot treasury" ||
		stored.ActivatedAt.Before(stored.CreatedAt) {
		t.Fatalf("stored binding = %+v", stored)
	}
	var audited string
	if err := db.Raw(`SELECT actor_id || ' | ' || (metadata ->> 'reason') || ' | ' || (after_state ->> 'main_address')
	                    FROM audit_events WHERE action = 'chain_signer_binding.bind' AND target_id = ?`,
		ethereum.String()).Row().Scan(&audited); err != nil ||
		audited != "cli:alice | mainnet pilot treasury | "+evmTreasury {
		t.Fatalf("the bind's audit row is %q (%v)", audited, err)
	}

	out, err = bindAtTheCLI(t, db, derive, ethereum, evmTreasury)
	if err != nil || !strings.Contains(out, "already bound to "+evmTreasury+"; nothing changed") {
		t.Fatalf("binding again printed %q, %v", out, err)
	}
	if bindings, audits := bindingsAndAudits(t, db); bindings != 1 || audits != 1 {
		t.Fatalf("binding again left %d bindings and %d audit rows, want 1 and 1", bindings, audits)
	}
}

// The row is immutable, so a stored one is never replaced; a mistyped one is named, with the only recovery.
func TestBindTreasuryRefusesToReplaceAStoredBinding(t *testing.T) {
	db := catalogDB(t)
	bsc := constants.GetBSCBlockchainID(models.BSCMainnet)
	tronID := constants.GetTronBlockchainID(models.TronMainnet)
	now := time.Now().UTC()
	for network, address := range map[uuid.UUID]string{bsc: otherSeedsEVM, tronID: mistypedTronCopy} {
		profile, coinType, path := "bsc-env", int64(60), "m/44'/60'/0'/0/0"
		if network == tronID {
			profile, coinType, path = "local", 195, "m/44'/195'/0'/0/0"
		}
		if err := db.Create(&models.ChainSignerBinding{
			BlockchainID: network, SignerProfile: profile, DerivationScheme: "bip44", CoinType: coinType,
			MainAddress: address, MainDerivationPath: path, ActivatedAt: now, CreatedBy: "typed by hand",
			ChangeReason: "before bind-treasury", CreatedAt: now,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	bscTreasury := ethereumTreasury()
	bscTreasury.Profile = "bsc-env"
	_, err := bindAtTheCLI(t, db, derivesFor(bsc, bscTreasury, "BSC_WALLET_MNEMONIC and BSC_WALLET_PASSPHRASE"),
		bsc, evmTreasury)
	if err == nil || !strings.Contains(err.Error(), `is already bound to "`+otherSeedsEVM+`"`) ||
		!strings.Contains(err.Error(), "recreate the api with the seed and passphrase that derive it") ||
		errors.Is(err, provisioning.ErrSignerAddressMistyped) {
		t.Fatalf("bind over another seed's binding = %v", err)
	}

	tronBinding := provisioning.SignerBinding{Profile: "local", DerivationScheme: "bip44", CoinType: 195,
		MainAddress: tronTreasury, MainDerivationPath: "m/44'/195'/0'/0/0"}
	_, err = bindAtTheCLI(t, db, derivesFor(tronID, tronBinding, "TRON_WALLET_MNEMONIC and TRON_WALLET_PASSPHRASE"),
		tronID, tronTreasury)
	if !errors.Is(err, provisioning.ErrSignerAddressMistyped) ||
		!strings.Contains(err.Error(), "recreate the launch database") {
		t.Fatalf("bind over a mistyped binding = %v, want ErrSignerAddressMistyped with its recovery", err)
	}
	if _, audits := bindingsAndAudits(t, db); audits != 0 {
		t.Fatalf("a refused bind wrote %d audit rows", audits)
	}
	var addresses []string
	if err := db.Raw(`SELECT main_address FROM chain_signer_bindings ORDER BY main_address`).
		Scan(&addresses).Error; err != nil || strings.Join(addresses, ",") != otherSeedsEVM+","+mistypedTronCopy {
		t.Fatalf("stored bindings are %v (%v), want both untouched", addresses, err)
	}
}

// The immutable row and its audit record keep the reason, so it obeys the sweep doors' rule.
func TestBindTreasuryRefusesAReasonTheRowCannotKeep(t *testing.T) {
	db := catalogDB(t)
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	deps := Dependencies{
		Treasuries: derivesFor(ethereum, ethereumTreasury(), "ETHEREUM_WALLET_MNEMONIC and ETHEREUM_WALLET_PASSPHRASE")}
	bind := func(reason string) error {
		return Run(context.Background(), db, deps, &strings.Builder{}, []string{"bind-treasury", "-network",
			ethereum.String(), "-address", evmTreasury, "-operator", "alice", "-reason", reason})
	}
	for name, reason := range map[string]string{
		"201 letters of two bytes": strings.Repeat("я", 201), "a line break": "pilot\ntreasury",
		"a zero-width space": "pilot​treasury", "a bidi override": "pilot ‮treasury‬",
		"invalid UTF-8": "pilot \xff treasury",
	} {
		want := "-reason must be 1 to 200 printable characters; nothing was bound"
		if name == "invalid UTF-8" {
			want = "-reason is not UTF-8 text; check the terminal's encoding; nothing was bound"
		}
		if err := bind(reason); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("bind-treasury took %s as its reason: %v", name, err)
		}
	}
	if bindings, audits := bindingsAndAudits(t, db); bindings != 0 || audits != 0 {
		t.Fatalf("refused reasons wrote %d bindings and %d audit rows", bindings, audits)
	}
	if err := bind(strings.Repeat("я", 200)); err != nil {
		t.Fatalf("a reason of 200 two-byte letters was refused: %v", err)
	}
}

func TestBindTreasuryNamesWhatItCannotDo(t *testing.T) {
	ethereum := constants.GetEthereumBlockchainID(models.EthereumMainnet)
	derive := derivesFor(ethereum, ethereumTreasury(), "ETHEREUM_WALLET_MNEMONIC and ETHEREUM_WALLET_PASSPHRASE")
	if _, err := bindAtTheCLI(t, testutilDB(t), derive, ethereum, evmTreasury); err == nil ||
		!strings.Contains(err.Error(), "is not in this database yet: start the api once") {
		t.Fatalf("bind before the catalog exists = %v, want the first start named", err)
	}
	refused := func(context.Context, uuid.UUID) (provisioning.DerivedTreasury, error) {
		return provisioning.DerivedTreasury{}, errors.New("ETHEREUM_WALLET_MNEMONIC is empty in this environment")
	}
	if _, err := bindAtTheCLI(t, catalogDB(t), refused, ethereum, evmTreasury); err == nil ||
		!strings.Contains(err.Error(), "ETHEREUM_WALLET_MNEMONIC is empty in this environment; nothing was bound") {
		t.Fatalf("bind with no seed = %v, want the seed's refusal", err)
	}
	if _, err := bindAtTheCLI(t, catalogDB(t), nil, ethereum, evmTreasury); err == nil {
		t.Fatal("bind-treasury bound with nothing to derive from")
	}
}
