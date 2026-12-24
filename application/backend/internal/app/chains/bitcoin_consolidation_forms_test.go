package chains

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinoutbound"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/bitcointest"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Per form: a contended start, allocation, restart, then the restarted process signs; no deposit key is derived here.
func TestAProvisionedDeploymentConsolidatesEveryAddressFormUnderRestartAndContention(t *testing.T) {
	t.Parallel()
	for _, form := range []struct {
		addressType string
		prefix      string
	}{
		{"p2tr", "tb1p"},
		{"p2wpkh", "tb1q"},
	} {
		t.Run(form.addressType, func(t *testing.T) {
			lane := provisionBitcoinSweepLane(t, form.addressType, form.prefix)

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

// P2PKH is checked positively (signet shares testnet's m/n prefix); exclusion would pass a mainnet address.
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

// Executes each input's script: a wrong signature is still well-formed bytes.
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

func provisionBitcoinSweepLane(t *testing.T, addressType, prefix string) bitcoinSweepLane {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	testutil.SeedConfirmationPolicy(t, db, chainids.GetBitcoinBlockchainID(models.BitcoinSignet), 2)

	node := &bitcoinSweepNode{}
	lanes := map[string]string{
		"BITCOIN_WALLET_ADDRESS_TYPE": addressType,
		// Below the three 0.004 BTC coins' net, so the lane moves them rather than waits.
		"BITCOIN_SWEEP_MINIMUM_SAT": "10000",
	}

	// Contended start: a replica holds this form's root uncommitted, so this process must adopt it.
	chain := configureBitcoinChain(t, bitcoinUnreachableNode, lanes)
	treasury, derivationPath := deriveBitcoinTreasury(t, chain, config.ModeTestnet)
	networkID := chainids.GetBitcoinBlockchainID(chain.network())
	winnerID, err := raceTheBitcoinCustodyRoot(t, db, networkID, treasury, derivationPath, func() error {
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

	bundle, err := bitcoinruntime.New(db, newBitcoinSweepChainNode(), bitcoinruntime.Network{
		BlockchainID: networkID, Reference: bitcoinruntime.SignetReference,
	}, bitcoinSweepRuntimeConfig())
	if err != nil {
		t.Fatalf("compose the Bitcoin runtime: %v", err)
	}
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the Bitcoin runtime: %v", err)
	}
	seedSignerBinding(t, db, networkID, chain)

	mainWallet, err := chain.manager.GetMainWallet()
	if err != nil {
		t.Fatalf("load the treasury wallet: %v", err)
	}
	if mainWallet.GetAddress().String() != treasury {
		t.Fatalf("the recovered %s manager treasury is %s, the adopted root is %s",
			addressType, mainWallet.GetAddress(), treasury)
	}

	assetID := bitcoinNativeAssetID(t, db, networkID)
	seedBitcoinLedgerAccount(t, db, networkID, assetID)
	blockID, chainTxID := seedBitcoinCoinProvenance(t, db, networkID)

	lane := bitcoinSweepLane{
		db: db, chain: chain, node: node, treasury: treasury,
		prevouts: map[wire.OutPoint]*wire.TxOut{},
	}
	for index := range bitcoinSweepDepositCount {
		wallet, err := createWallet(t.Context(), db, chain.manager.CreateWallet, uuid.New())
		if err != nil {
			t.Fatalf("allocate deposit wallet %d: %v", index, err)
		}
		address := wallet.GetAddress().String()
		lane.deposits = append(lane.deposits, address)
		registerBitcoinDepositWallet(t, db, networkID, address, index)

		txid := fmt.Sprintf("%064x", 0xa100+index)
		script := lane.prevoutScript(t, address)
		fundBitcoinDepositCoin(t, db, networkID, txid, address, script,
			bitcoinSweepDepositSat, blockID, chainTxID)
		lane.prevouts[bitcoinOutpoint(t, txid, 0)] =
			wire.NewTxOut(bitcoinSweepDepositSat, script)
	}
	lastIssuedIndex := bitcoinHighestWalletIndex(t, db, winnerID)

	restarted := newBitcoinContainmentChain(
		t, db, config.ModeTestnet, bitcoinUnreachableNode, lanes)
	if restartedRoot := assertOneBitcoinCustodyRoot(
		t, db, networkID, treasury); restartedRoot != winnerID {
		t.Fatalf("the restarted %s process adopted custody root %s, the replicas "+
			"left %s", addressType, restartedRoot, winnerID)
	}
	afterRestart, err := createWallet(t.Context(), db, restarted.manager.CreateWallet, uuid.New())
	if err != nil {
		t.Fatalf("allocate a %s deposit wallet after the restart: %v", addressType, err)
	}
	if next := bitcoinHighestWalletIndex(t, db, winnerID); next != lastIssuedIndex+1 {
		t.Fatalf("the restarted %s process allocated index %d, the previous one had "+
			"issued up to %d; address issuance restarted rather than continued",
			addressType, next, lastIssuedIndex)
	}
	assertBitcoinAddressForm(t, afterRestart.GetAddress().String(), prefix, addressType)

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

// Read from the database: a restart that reset indexing to 0 allocates the same number of wallets.
func bitcoinHighestWalletIndex(t *testing.T, db *gorm.DB, metaID uuid.UUID) int {
	t.Helper()
	var highest int
	if err := db.Raw(`SELECT coalesce(max(derivation_index), -1) FROM wallets WHERE meta_id = ?`,
		metaID).Row().Scan(&highest); err != nil {
		t.Fatalf("read the allocated wallet indexes: %v", err)
	}
	return highest
}

// Stored txids are Core's reversed-hex display form.
func bitcoinOutpoint(t *testing.T, txid string, vout uint32) wire.OutPoint {
	t.Helper()
	hash, err := chainhash.NewHashFromStr(txid)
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

func seedBitcoinLedgerAccount(t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID) {
	t.Helper()
	accountID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO ledger_accounts (
			id, blockchain_id, chain_asset_id, status, created_at, updated_at
		) VALUES (?, ?, ?, 'active', now(), now())`,
		accountID, networkID, assetID)
}

func seedBitcoinCoinProvenance(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	blockHash := strings.Repeat("22", 32)
	blockID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 5, ?, ?, now(), 'canonical', now(), now())`,
		blockID, networkID, blockHash, strings.Repeat("33", 32))

	// Read, not hardcoded: a CHECK ties the confirmation snapshot to the policy it names.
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
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 5, ?, 'confirmed', ?, ?, ?, ?, 0, 100,
			now(), now(), false, now(), now())`,
		chainTxID, networkID, strings.Repeat("44", 32), blockID, blockHash,
		policyID, version, required, required)
	return blockID, chainTxID
}

func registerBitcoinDepositWallet(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, address string, index int,
) {
	t.Helper()
	var walletID uuid.UUID
	if err := db.Raw(`SELECT id FROM wallets WHERE address = ?`, address).
		Row().Scan(&walletID); err != nil {
		t.Fatalf("the manager wrote no wallet row for %s: %v", address, err)
	}
	// 'completed': every sweep selection requires it, and 'pending' is silently never swept.
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'active', 'completed', now(), 'forms-test', now(), now())`,
		uuid.New(), networkID, walletID,
		fmt.Sprintf("forms-%s-%d", networkID.String()[:8], index),
		bitcoinExternalAddressType(t, db, address), address)
}

func bitcoinExternalAddressType(t *testing.T, _ *gorm.DB, address string) string {
	t.Helper()
	switch {
	case strings.HasPrefix(address, "tb1p"):
		return "p2tr"
	case strings.HasPrefix(address, "tb1"):
		return "p2wpkh"
	default:
		return "p2pkh"
	}
}

func fundBitcoinDepositCoin(
	t *testing.T, db *gorm.DB, networkID uuid.UUID,
	txid, address string, script []byte, sats int64, blockID, chainTxID uuid.UUID,
) {
	t.Helper()
	testutil.MustExec(t, db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status
		) VALUES (?, ?, ?, 0, ?, ?, ?, ?, 5, ?, 'available')`,
		uuid.New(), networkID, txid, address, script, sats, blockID, chainTxID)
}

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
	return bitcoinruntime.Config{Owner: "bitcoin-forms-runtime", MaxReorgDepth: 1}
}

type bitcoinSweepChainNode struct{}

func newBitcoinSweepChainNode() *bitcoinSweepChainNode { return &bitcoinSweepChainNode{} }

// Signet's real genesis: SignetReference is its first 32 characters.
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
		// The Source refuses a header without previousblockhash, so block 0 gets a fabricated one.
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

func (n *bitcoinSweepChainNode) StreamBlock(
	ctx context.Context, hash string, read func(*httpclient.JSONStream) error,
) error {
	raw, err := n.Block(ctx, hash, 3)
	return bitcointest.Stream(raw, err, read)
}

func (n *bitcoinSweepChainNode) ChainInfo(
	context.Context,
) (chainbitcoin.ChainInfo, error) {
	// Bitcoin Core 25.1.0, unpruned: the only shape that can serve prevouts.
	return chainbitcoin.ChainInfo{Version: 250100}, nil
}
