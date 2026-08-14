package chains

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/bitcoinoutbound"
	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/testutil"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestAProvisionedDeploymentConsolidatesEveryAddressFormUnderRestartAndContention
// is G2 item 4, extended to the restart and concurrency dimension the criterion
// also names.
//
// The item asks for a real Provision deployment to consolidate P2PKH,
// P2SH-P2WPKH, P2WPKH and P2TR inputs, and says a fake resolver does not
// satisfy it. Both halves matter and the second is the harder one: every
// existing consolidation test hands the signer a map of keys the test itself
// derived. That proves the transaction builder, not the deployment — a
// production resolver that could not find a deposit key would leave all of them
// green while every real consolidation failed after the holds were taken.
//
// So this composes the chain the way the process does — envconfig, Init, the
// runtime's own Provision — allocates deposit wallets through the WALLET
// MANAGER, and consolidates through buildSweepWorker, which is the call that
// binds managerKeyResolver. Nothing here derives a deposit key.
//
// # Why the forms and the restart/concurrency dimension had to meet
//
// They were proved apart. The four forms were proved by this test and the signer
// binding one, both single-process and uncontended; restart and concurrency were
// proved only by TestTheBitcoinTreasuryHasOneOwnerUnderReplicasAndRestarts,
// which pinned p2wpkh at both of its call sites and never reached the composed
// runtime. Nothing crossed them, so the deployment that had actually been shown
// to survive a replica race and a restart was one specific form's, and the forms
// that had been shown to consolidate had never been restarted.
//
// Each subtest therefore runs the whole life of one form's deployment in order:
//
//	CONTENDED START   the process under test LOSES the race to materialize its
//	                  own custody root and must adopt the winner's rather than
//	                  fail or mint a second one
//	ALLOCATE          that recovered manager issues the deposit addresses, which
//	                  are asserted to be this form's encoding
//	RESTART           a second process, fresh manager and repository handle, same
//	                  database, must adopt the same root and CONTINUE the index
//	                  space rather than restart it at 0
//	CONSOLIDATE       and the RESTARTED process signs for coins the pre-restart
//	                  process allocated — re-deriving each key from the stored
//	                  index and path, which is where a form whose generator or
//	                  path was mis-wired stops being able to spend its own money
//
// # On "mixed in one transaction"
//
// One deployment's addresses are all one form, and that is not an accident of
// the fixture. NewWalletManager closes over a single addressType and a single
// key generator, so Derive(index) renders one form for every index — treasury
// and deposits alike — and the custody root refuses a configuration whose
// derived treasury differs from the one the chain is already bound to
// (TestChangingTheBitcoinAddressTypeIsRefusedOnceWalletsExist). A coin set
// spanning several forms is therefore not a state this deployment can reach.
//
// What IS reachable, and what this proves, is that whichever of the four a
// deployment is configured with, a consolidation over it signs and VALIDATES.
// Each input's script is executed below rather than merely produced: a witness
// that is well-formed and wrong looks exactly like a correct one to any
// assertion that only counts bytes.
func TestAProvisionedDeploymentConsolidatesEveryAddressFormUnderRestartAndContention(t *testing.T) {
	for _, form := range []struct {
		addressType string
		prefix      string
	}{
		{"p2tr", "tb1p"},
		{"p2wpkh", "tb1q"},
		{"p2sh", "2"},
		{"p2pkh", ""},
	} {
		t.Run(form.addressType, func(t *testing.T) {
			lane := provisionBitcoinSweepLane(t, form.addressType, form.prefix)

			// The deposits really are the form under test, or the four subtests
			// would be one subtest run four times.
			for _, address := range lane.deposits {
				assertBitcoinAddressForm(t, address, form.prefix, form.addressType)
			}

			settings := lane.chain.cfg.Sweep
			if err := lane.worker.OpenSweep(t.Context(), lane.network, settings); err != nil {
				t.Fatalf("open the %s consolidation: %v", form.addressType, err)
			}
			if err := lane.worker.SweepNext(t.Context(), settings); err != nil {
				t.Fatalf("run the %s consolidation: %v", form.addressType, err)
			}

			if lane.node.sent == nil {
				t.Fatalf("the %s consolidation sent nothing to the node; a lane "+
					"that selects no coins looks exactly like one with none",
					form.addressType)
			}
			transaction := decodeBitcoinTransaction(t, lane.node.sent)
			if len(transaction.TxIn) != len(lane.deposits) {
				t.Fatalf("the %s consolidation spends %d inputs, want the %d deposit coins",
					form.addressType, len(transaction.TxIn), len(lane.deposits))
			}
			verifyBitcoinInputs(t, transaction, lane.prevouts)

			// And the money went to the treasury, not merely somewhere valid.
			treasuryScript := lane.prevoutScript(t, lane.treasury)
			paid := false
			for _, output := range transaction.TxOut {
				if bytes.Equal(output.PkScript, treasuryScript) {
					paid = true
				}
			}
			if !paid {
				t.Fatalf("the %s consolidation pays no output to the treasury %s",
					form.addressType, lane.treasury)
			}
		})
	}
}

// assertBitcoinAddressForm pins an address to its encoding rather than to what
// the configuration claimed. Every fixture in this package runs on signet,
// which shares testnet's base58 prefixes (chaincfg/v2's SigNetParams sets
// PubKeyHashAddrID: 0x6f, the same "starts with m or n" byte as
// TestNet3Params) — so a legacy P2PKH address here is checked POSITIVELY
// against that prefix, not by excluding the bech32 and P2SH prefixes. The old
// exclusion check ("not tb1, not 2") would also have accepted a MAINNET
// legacy address (PubKeyHashAddrID 0x00, "starts with 1") as a pass, which is
// exactly the wrong-network mistake this helper exists to catch.
func assertBitcoinAddressForm(t *testing.T, address, prefix, addressType string) {
	t.Helper()
	if prefix == "" {
		if !strings.HasPrefix(address, "m") && !strings.HasPrefix(address, "n") {
			t.Fatalf("%s allocated %q, want a testnet/signet legacy address "+
				"(m- or n-prefixed)", addressType, address)
		}
		return
	}
	if !strings.HasPrefix(address, prefix) {
		t.Fatalf("%s allocated %q, want a %q address", addressType, address, prefix)
	}
}

func decodeBitcoinTransaction(t *testing.T, wireBytes []byte) *wire.MsgTx {
	t.Helper()
	transaction := wire.NewMsgTx(wire.TxVersion)
	if err := transaction.Deserialize(bytes.NewReader(wireBytes)); err != nil {
		t.Fatalf("decode the consolidation the lane sent: %v", err)
	}
	return transaction
}

// verifyBitcoinInputs EXECUTES every input's script against the output it
// spends. This is the difference between "a transaction was produced" and "a
// transaction that a node would accept was produced": a signature over the wrong
// sighash, the wrong key, or the wrong script type is still bytes in the right
// places, and only the engine can tell them apart.
func verifyBitcoinInputs(t *testing.T, transaction *wire.MsgTx, prevouts map[wire.OutPoint]*wire.TxOut) {
	t.Helper()
	fetcher := txscript.NewMultiPrevOutFetcher(prevouts)
	sigHashes := txscript.NewTxSigHashes(transaction, fetcher)
	for index, input := range transaction.TxIn {
		prevout, known := prevouts[input.PreviousOutPoint]
		if !known {
			t.Fatalf("input %d spends %s, which this deployment does not own",
				index, input.PreviousOutPoint)
		}
		engine, err := txscript.NewEngine(
			prevout.PkScript, transaction, index,
			txscript.StandardVerifyFlags, nil, sigHashes, prevout.Value, fetcher)
		if err != nil {
			t.Fatalf("build the script engine for input %d: %v", index, err)
		}
		if err := engine.Execute(); err != nil {
			t.Fatalf("input %d does not satisfy the script it spends: %v", index, err)
		}
	}
}

// ── the lane ───────────────────────────────────────────────────────────────

type bitcoinSweepLane struct {
	db       *gorm.DB
	chain    *bitcoinChain
	worker   *bitcoinoutbound.Worker
	network  bitcoinoutbound.SweepNetwork
	node     *bitcoinSweepNode
	treasury string
	deposits []string
	prevouts map[wire.OutPoint]*wire.TxOut
}

func (l bitcoinSweepLane) prevoutScript(t *testing.T, address string) []byte {
	t.Helper()
	decoded, err := btcaddress.DecodeAddress(address, &chaincfg.SigNetParams)
	if err != nil {
		t.Fatalf("decode %q: %v", address, err)
	}
	script, err := txscript.PayToAddrScript(decoded)
	if err != nil {
		t.Fatalf("build the script for %q: %v", address, err)
	}
	return script
}

const (
	bitcoinSweepDepositCount = 3
	bitcoinSweepDepositSat   = 400_000
)

// provisionBitcoinSweepLane composes the deployment as the LOSER of a replica
// race, provisions its canonical configuration through the runtime's own
// Provision, allocates deposit wallets through the wallet manager, restarts the
// process, and funds a coin on each deposit.
func provisionBitcoinSweepLane(t *testing.T, addressType, prefix string) bitcoinSweepLane {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)

	node := &bitcoinSweepNode{}
	lanes := map[string]string{
		"BITCOIN_WALLET_ADDRESS_TYPE": addressType,
		"BITCOIN_SWEEP_ENABLED":       "true",
		"BITCOIN_SWEEP_OWNER":         "bitcoin-forms-sweep",
		// Below what three coins of 0.004 BTC net out to, so the lane has a
		// reason to move them rather than wait for more.
		"BITCOIN_SWEEP_MINIMUM_SAT": "10000",
	}

	// A CONTENDED START. The deployment does not get to materialize its own
	// custody root: another replica is already holding one, uncommitted, so this
	// process's INSERT blocks on uq_wallet_meta_blockchain and has to take
	// EnsureInit's recovery arm. Everything below therefore runs on a manager
	// that ADOPTED its root rather than created it — which is what a rolling
	// deploy hands the second process to start, and what no four-form test
	// reached.
	//
	// The winner's row carries THIS form's treasury, derived through the
	// deployment's own generator. That is what makes the four subtests four
	// different races: a p2tr replica adopting a p2wpkh root is a different
	// event, and it is covered by
	// TestABitcoinReplicaOfAnotherFormRefusesToAdoptTheRootItLost.
	chain := configureBitcoinChain(t, bitcoinUnreachableNode, lanes)
	treasury, _ := deriveBitcoinTreasury(t, chain, config.ModeTestnet)
	networkID := constants.GetBitcoinBlockchainID(chain.network())
	winnerID, err := raceTheBitcoinCustodyRoot(t, db, networkID, treasury, func() error {
		return initBitcoinChain(chain, db, config.ModeTestnet)
	})
	if err != nil {
		t.Fatalf("the losing %s replica refused to start: %v; it must adopt the "+
			"winner's root rather than fail, or a rolling deploy stops half the "+
			"fleet on a race that is entirely normal", addressType, err)
	}
	if adopted := assertOneBitcoinCustodyRoot(t, db, networkID, treasury); adopted != winnerID {
		t.Fatalf("the losing %s replica left custody root %s, the winner committed %s",
			addressType, adopted, winnerID)
	}

	// The canonical configuration comes from the runtime's own Provision — the
	// CAIP-2 identity, the native asset, the confirmation policy and the
	// checkpoint — rather than from rows this test inserts.
	bundle, err := bitcoinruntime.New(db, newBitcoinSweepChainNode(), bitcoinruntime.Network{
		BlockchainID: networkID, Reference: bitcoinruntime.SignetReference,
	}, bitcoinSweepRuntimeConfig())
	if err != nil {
		t.Fatalf("compose the Bitcoin runtime: %v", err)
	}
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the Bitcoin runtime: %v", err)
	}
	seedBitcoinSignerBinding(t, db, chain)

	// The recovered manager's own treasury, not the one the fixture derived: a
	// process that adopted a root it did not write must still agree with it, or
	// it would consolidate to an address the database does not call the treasury.
	mainWallet, err := chain.manager.GetMainWallet()
	if err != nil {
		t.Fatalf("load the treasury wallet: %v", err)
	}
	if mainWallet.GetAddress().String() != treasury {
		t.Fatalf("the recovered %s manager treasury is %s, the adopted root is %s",
			addressType, mainWallet.GetAddress(), treasury)
	}

	assetID := bitcoinNativeAssetID(t, db, networkID)
	seedBitcoinProjectAccount(t, db, networkID, assetID)
	blockID, chainTxID := seedBitcoinCoinProvenance(t, db, networkID)

	lane := bitcoinSweepLane{
		db: db, chain: chain, node: node, treasury: treasury,
		prevouts: map[wire.OutPoint]*wire.TxOut{},
	}
	for index := 0; index < bitcoinSweepDepositCount; index++ {
		wallet, err := chain.manager.CreateWalletWithID(t.Context(), uuid.New())
		if err != nil {
			t.Fatalf("allocate deposit wallet %d: %v", index, err)
		}
		address := wallet.GetAddress().String()
		lane.deposits = append(lane.deposits, address)
		registerBitcoinDepositWallet(t, db, networkID, address, index)

		txid := fmt.Sprintf("0x%064x", 0xa100+index)
		script := lane.prevoutScript(t, address)
		fundBitcoinDepositCoin(t, db, networkID, txid, address, script,
			bitcoinSweepDepositSat, blockID, chainTxID)
		lane.prevouts[bitcoinOutpoint(t, txid, 0)] =
			wire.NewTxOut(bitcoinSweepDepositSat, script)
	}
	lastIssuedIndex := bitcoinHighestWalletIndex(t, db, winnerID)

	// A RESTART. New chain, new wallet manager, new repository handle, the same
	// database — which is what the process is after a deploy or a crash. It must
	// adopt the root the previous process left rather than mint a second one
	// beside it, and the address it allocates next must CONTINUE the index space:
	// restarting at 0 re-issues an address that already belongs to somebody, and
	// nothing reports a fault when it does.
	restarted := newBitcoinContainmentChain(
		t, db, config.ModeTestnet, bitcoinUnreachableNode, lanes)
	if restartedRoot := assertOneBitcoinCustodyRoot(
		t, db, networkID, treasury); restartedRoot != winnerID {
		t.Fatalf("the restarted %s process adopted custody root %s, the replicas "+
			"left %s", addressType, restartedRoot, winnerID)
	}
	afterRestart, err := restarted.manager.CreateWalletWithID(t.Context(), uuid.New())
	if err != nil {
		t.Fatalf("allocate a %s deposit wallet after the restart: %v", addressType, err)
	}
	if next := bitcoinHighestWalletIndex(t, db, winnerID); next != lastIssuedIndex+1 {
		t.Fatalf("the restarted %s process allocated index %d, the previous one had "+
			"issued up to %d; address issuance restarted rather than continued",
			addressType, next, lastIssuedIndex)
	}
	// And it is still THIS form. A restart re-reads BITCOIN_WALLET_ADDRESS_TYPE
	// and re-derives from it, so a form whose generator the restart resolved
	// differently would hand a customer an address the treasury cannot spend.
	assertBitcoinAddressForm(t, afterRestart.GetAddress().String(), prefix, addressType)

	// The RESTARTED process consolidates, over coins the pre-restart process
	// allocated. Every key is re-derived from the stored index and path by
	// managerKeyResolver, so this is the pass that would fail if a restart could
	// not reproduce the keys behind its own deposit addresses.
	worker, network, err := restarted.buildSweepWorker(networkID, node)
	if err != nil {
		t.Fatalf("build the sweep worker: %v", err)
	}
	if worker == nil {
		t.Fatal("a sweep-enabled deployment composed no consolidation worker")
	}
	lane.chain, lane.worker, lane.network = restarted, worker, network
	return lane
}

// bitcoinHighestWalletIndex is the deposit index space as the DATABASE holds it,
// which is what a restarting process continues from. Reading it back rather than
// counting allocations is the point: a restart that restarted indexing at 0
// would still have allocated the same NUMBER of wallets.
func bitcoinHighestWalletIndex(t *testing.T, db *gorm.DB, metaID uuid.UUID) int {
	t.Helper()
	var highest int
	if err := db.Raw(`SELECT coalesce(max("index"), -1) FROM wallets WHERE meta_id = ?`,
		metaID).Row().Scan(&highest); err != nil {
		t.Fatalf("read the allocated wallet indexes: %v", err)
	}
	return highest
}

// bitcoinOutpoint parses this deployment's stored txid spelling — "0x" plus
// Core's reversed-hex display form — into the outpoint the wire uses.
func bitcoinOutpoint(t *testing.T, txid string, vout uint32) wire.OutPoint {
	t.Helper()
	hash, err := chainhash.NewHashFromStr(strings.TrimPrefix(txid, "0x"))
	if err != nil {
		t.Fatalf("parse txid %q: %v", txid, err)
	}
	return wire.OutPoint{Hash: *hash, Index: vout}
}

func bitcoinNativeAssetID(t *testing.T, db *gorm.DB, networkID uuid.UUID) uuid.UUID {
	t.Helper()
	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, networkID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native Bitcoin asset: %v", err)
	}
	return assetID
}

func seedBitcoinProjectAccount(t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID) {
	t.Helper()
	projectID := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	accountID := uuid.New()
	mustExecChains(t, db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'active', now(), now())`,
		accountID, projectID, networkID, assetID)
}

// seedBitcoinCoinProvenance creates the block and transaction a coin must point
// at: the provenance columns on bitcoin_utxos are NOT NULL, so a coin cannot
// exist without saying where it came from.
func seedBitcoinCoinProvenance(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	blockHash := "0x" + strings.Repeat("22", 32)
	blockID := uuid.New()
	mustExecChains(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 5, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, networkID, blockHash, "0x"+strings.Repeat("33", 32))

	// Read, never assumed: the transaction's confirmation snapshot is CHECKed
	// against the policy it names, so a hardcoded count fails on a policy the
	// runtime provisioned with a different one.
	var policyID uuid.UUID
	var required, version int
	if err := db.Raw(`
		SELECT head.policy_id, policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads head
		  JOIN confirmation_policies policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, networkID).Row().Scan(&policyID, &required, &version); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}
	chainTxID := uuid.New()
	mustExecChains(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 5, ?, 'confirmed', ?, ?, 'count', ?, ?, 0, 100,
			now(), now(), false, now(), now())`,
		chainTxID, networkID, "0x"+strings.Repeat("44", 32), blockID, blockHash,
		policyID, version, required, required)
	return blockID, chainTxID
}

// registerBitcoinDepositWallet attributes an allocated address to the project.
// The wallets row itself was written by the manager; this is the deposit
// registration the consolidation lane reads to learn whose coins it is moving.
func registerBitcoinDepositWallet(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, address string, index int,
) {
	t.Helper()
	var walletID uuid.UUID
	if err := db.Raw(`SELECT id FROM wallets WHERE address = ?`, address).
		Row().Scan(&walletID); err != nil {
		t.Fatalf("the manager wrote no wallet row for %s: %v", address, err)
	}
	projectID := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	// history_sync_status must be 'completed': every sweep selection query
	// requires it, so a wallet left at 'pending' is silently never swept.
	mustExecChains(t, db, `
		INSERT INTO deposit_wallets (
			id, project_id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts,
			next_attempt_at, requested_by, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'active', 'completed',
			now(), 10, NULL, 'forms-test', now(), now(), now())`,
		uuid.New(), projectID, networkID, walletID,
		fmt.Sprintf("forms-%s-%d", networkID.String()[:8], index),
		bitcoinExternalAddressType(t, db, address),
		bitcoinExternalAddressType(t, db, address), address)
}

// bitcoinExternalAddressType reads the form back off the address itself, so the
// registration records what was allocated rather than what was configured.
func bitcoinExternalAddressType(t *testing.T, _ *gorm.DB, address string) string {
	t.Helper()
	switch {
	case strings.HasPrefix(address, "tb1p"):
		return "p2tr"
	case strings.HasPrefix(address, "tb1"):
		return "p2wpkh"
	case strings.HasPrefix(address, "2"):
		return "p2sh"
	default:
		return "p2pkh"
	}
}

func fundBitcoinDepositCoin(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	txid, address string, script []byte, sats int64, blockID, chainTxID uuid.UUID,
) {
	t.Helper()
	mustExecChains(t, db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status
		) VALUES (?, ?, ?, 0, ?, ?, ?, ?, 5, ?, 'available')`,
		uuid.New(), networkID, txid, address, script, sats, blockID, chainTxID)
}

func mustExecChains(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %q: %v", strings.Fields(query)[2], err)
	}
}

// ── the node ───────────────────────────────────────────────────────────────

// bitcoinSweepNode is the JSON-RPC boundary the consolidation lane talks to: a
// fee estimate and a broadcast, and nothing else. It keeps the exact bytes it
// was sent, which is what the signature verification runs over.
type bitcoinSweepNode struct{ sent []byte }

func (n *bitcoinSweepNode) Call(
	_ context.Context, method string, params ...any,
) (json.RawMessage, error) {
	switch method {
	case "estimatesmartfee":
		// 0.0001 BTC/kvB is 10 sat/vB, which is inside the shipped policy band.
		return json.RawMessage(`{"feerate":0.0001,"blocks":6}`), nil
	case "sendrawtransaction":
		if len(params) == 0 {
			return nil, fmt.Errorf("sendrawtransaction carried no transaction")
		}
		encoded, ok := params[0].(string)
		if !ok {
			return nil, fmt.Errorf("sendrawtransaction carried %T, want hex", params[0])
		}
		raw, err := hex.DecodeString(encoded)
		if err != nil {
			return nil, fmt.Errorf("decode the broadcast transaction: %w", err)
		}
		n.sent = raw
		transaction := wire.NewMsgTx(wire.TxVersion)
		if err := transaction.Deserialize(bytes.NewReader(raw)); err != nil {
			return nil, fmt.Errorf("the lane sent bytes that are not a transaction: %w", err)
		}
		return json.RawMessage(`"` + transaction.TxHash().String() + `"`), nil
	default:
		return nil, fmt.Errorf("unexpected Bitcoin RPC %q", method)
	}
}

func bitcoinSweepRuntimeConfig() bitcoinruntime.Config {
	return bitcoinruntime.Config{
		Enabled: true, Owner: "bitcoin-forms-runtime",
		RequiredConfirmations: 2, MaxReorgDepth: 1,
		ScannerPollInterval: 30 * time.Second, ScannerDrainTimeout: 10 * time.Second,
		ScannerLeaseDuration: time.Minute, ScannerStaleAfter: 10 * time.Minute,
		LiveDrainMaxSteps:        10,
		ConfirmationPollInterval: time.Minute, ConfirmationTimeout: 10 * time.Second,
		ConfirmationDrainMaxTransactions: 50,
		WatchdogPollInterval:             time.Minute, WatchdogTimeout: 30 * time.Second,
	}
}

// ── the runtime's node ─────────────────────────────────────────────────────

// bitcoinSweepChainNode is the canonical scanner's RPC boundary, which
// Provision reads to prove the node serves signet before it writes an immutable
// CAIP-2 identity. It serves two blocks and nothing else: this test provisions,
// it does not scan.
type bitcoinSweepChainNode struct{}

func newBitcoinSweepChainNode() *bitcoinSweepChainNode { return &bitcoinSweepChainNode{} }

// signetGenesisHash is signet's real genesis. bitcoinruntime.SignetReference is
// its first 32 characters, so a fabricated value here would describe a node on
// no network at all — which the runtime is right to refuse.
const signetGenesisHash = "00000008819873e925422c1ff0f99f7cc9bbb232af63a077a480a3633bee1ef6"

func (n *bitcoinSweepChainNode) sweepChainHash(position uint64) string {
	if position == 0 {
		return signetGenesisHash
	}
	return fmt.Sprintf("%064x", 0x1000+position)
}

func (n *bitcoinSweepChainNode) BlockCount(context.Context) (uint64, error) { return 1, nil }

func (n *bitcoinSweepChainNode) BlockHash(_ context.Context, position uint64) (string, error) {
	if position > 1 {
		return "", fmt.Errorf("block height %d out of range", position)
	}
	return n.sweepChainHash(position), nil
}

func (n *bitcoinSweepChainNode) Block(
	_ context.Context, hash string, _ int,
) (json.RawMessage, error) {
	for position := uint64(0); position <= 1; position++ {
		if n.sweepChainHash(position) != hash {
			continue
		}
		// The Source refuses a header without previousblockhash, so block 0
		// carries a fabricated ancestor rather than none.
		parent := fmt.Sprintf("%064x", 0x0fff)
		if position > 0 {
			parent = n.sweepChainHash(position - 1)
		}
		return json.RawMessage(fmt.Sprintf(
			`{"hash":%q,"height":%d,"time":%d,"previousblockhash":%q,"tx":[
				{"txid":%q,
				 "vin":[{"coinbase":"03a01f0c","sequence":4294967295}],
				 "vout":[{"value":6.25,"n":0,"scriptPubKey":{"address":%q}}]}
			]}`,
			hash, position, 1_690_000_000+int64(position)*600, parent,
			fmt.Sprintf("%064x", 0xc000+position),
			"3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy")), nil
	}
	return nil, fmt.Errorf("block not found: %s", hash)
}

func (n *bitcoinSweepChainNode) ChainInfo(
	context.Context,
) (chainbitcoin.ChainInfo, error) {
	// Bitcoin Core 25.1.0, unpruned: the only shape that can serve prevouts.
	return chainbitcoin.ChainInfo{Version: 250100}, nil
}
