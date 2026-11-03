package ops

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
)

// One quick retry and a short wait: refusal tests read a failing node twice, not over minutes.
func init() {
	reanchorRetryDelays, reanchorCallTimeout = []time.Duration{time.Millisecond}, 500*time.Millisecond
}

const (
	reanchorChainID = 11155111
	reanchorTip     = 10 // the last block the wedged scanner holds
	reanchorAnchor  = 90 // finalized: the fake chain's head is 100, finalized 98
	reanchorReason  = "BSC receipts pruned past the outage; gap proven on the archive"
)

// A Sepolia-like network whose live scanner holds blocks 1..10 and waits on 11 as the pruned node no longer keeps it.
type reanchorFixture struct {
	db                                *gorm.DB
	network, checkpoint               uuid.UUID
	chain                             *testutil.FakeEVMChain
	treasury, deposit, foreign, token common.Address
}

func seedReanchor(t *testing.T) *reanchorFixture {
	t.Helper()
	db := testutilDB(t)
	f := &reanchorFixture{
		db: db, network: uuid.New(), checkpoint: uuid.New(), chain: testutil.NewFakeEVMChain(t, reanchorChainID, 100),
		treasury: common.HexToAddress("0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA"),
		deposit:  common.HexToAddress("0x2D23690a2960674D90E421DC123ed6FF022d5102"),
		foreign:  common.HexToAddress("0x1111111111111111111111111111111111111111"),
		token:    common.HexToAddress("0xaa8e23fb1079ea71e0a56f48a2aa51851d8433d0"),
	}
	f.chain.Retain(20)
	coinID, tokenCoinID, chainID, suffix := uuid.New(), uuid.New(), uuid.New(), f.network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Anchor Coin', 'ANC', true),
		(?, ?, 'Anchor Token', 'ATK', true)`, coinID, "anc-"+suffix, tokenCoinID, "atk-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Anchor Chain', 'ANC', ?, true)`,
		chainID, "eip155-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Re-anchor test', 'ANC', 'testnet')`,
		f.network, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: f.network, Namespace: "eip155", Reference: strconv.Itoa(reanchorChainID), NativeDecimals: 18,
		RequiredConfirmations: 1, ProvisioningReason: "re-anchor test", VerificationSource: "test",
	}}, "re-anchor-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id
		) VALUES (?, ?, ?, 'evm_erc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1, ?)`,
		uuid.New(), f.network, "evm_erc20:"+strings.ToLower(f.token.Hex()), strings.ToLower(f.token.Hex()), tokenCoinID)
	metaID := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, f.treasury.Hex(), f.network)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/60h/0h/0/0', now(), now()), (?, ?, ?, 1, 'm/44h/60h/0h/0/1', now(), now())`,
		uuid.New(), f.treasury.Hex(), metaID, uuid.New(), f.deposit.Hex(), metaID)
	var tipID uuid.UUID
	for position := uint64(1); position <= reanchorTip; position++ {
		tipID = uuid.New()
		metadata := `{"stream":"live:evm:canonical:v1"}`
		if position == reanchorTip {
			metadata = `{"stream":"live:evm:canonical:v1","trace_method":"trace_block"}`
		}
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality,
			                          metadata)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', ?::jsonb)`,
			tipID, f.network, position, f.chain.Hash(position).Hex(), f.chain.Hash(position-1).Hex(), metadata)
	}
	// A deposit the scanner recorded before the wedge: the archive must return it for its logs to count.
	f.recordTransfer(t, 8, f.chain.Transfer(8, f.token, f.foreign, f.deposit, 5))
	f.chain.Credit(9, f.treasury, 1_000)
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position, last_block_id, last_block_hash,
			observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, last_error, lease_owner, lease_acquired_at, lease_expires_at, created_at, updated_at
		) VALUES (?, ?, ?, 1, 7, ?, ?, ?, 12, ?, now(), now() - interval '2 days', true, 2, ?,
		          'a scanner step reading block 11', now(), now() + interval '1 hour', now(), now())`,
		f.checkpoint, f.network, chainevm.Stream, reanchorTip+1, tipID, f.chain.Hash(reanchorTip).Hex(),
		f.chain.Hash(12).Hex(), chainevm.NodeHistoryUnavailable)
	return f
}

// As ingestion records an allowlisted ERC-20 Transfer: the event, and both parties' effects.
func (f *reanchorFixture) recordTransfer(t *testing.T, position uint64, logIndex uint) {
	t.Helper()
	txID, eventID := uuid.New(), uuid.New()
	hash := crypto.Keccak256Hash([]byte("recorded transfer")).Hex()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale, scanner_lag, created_at, updated_at
		) SELECT ?, block.blockchain_id, ?, block.id, block.position, block.block_hash, 'confirmed', true,
		         head.policy_id, policy.version, 'count', 1, 1, 0, 100, block.position, now(), now(), false, 0, now(), now()
		    FROM chain_blocks AS block
		    JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
		    JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		   WHERE block.blockchain_id = ? AND block.position = ?`, txID, hash, f.network, position)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time, metadata
		) SELECT ?, blockchain_id, id, position, block_hash, ?, 'reanchor-test:' || ?, ?, ?, 'node', 'canonical',
		         'finalized', 1, now(), jsonb_build_object('contract_address', ?::text, 'log_index', ?::bigint)
		    FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
		eventID, txID, hash, hash, chainevm.EventKindERC20Transfer, strings.ToLower(f.token.Hex()), logIndex,
		f.network, position)
	for index, party := range []struct {
		side    string
		address common.Address
		amount  string
	}{{"from", f.foreign, "-5"}, {"to", f.deposit, "5"}} {
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) SELECT ?, blockchain_id, ?, ? || ':' || lower(?), ?, id, lower(?), ?::numeric / 1000000, ?, 'balance_delta'
			    FROM chain_assets WHERE blockchain_id = ? AND standard = 'evm_erc20'`,
			uuid.New(), eventID, party.side, party.address.Hex(), index, party.address.Hex(), party.amount, party.amount,
			f.network)
	}
}

// The configured node is the pruned view; the archive is whatever URL the operator passes.
func (f *reanchorFixture) nodes(configuredURL string) ReanchorNodeOpener {
	return func(_ context.Context, network uuid.UUID, archiveURL string) (
		*eth_client.EthereumClient, *eth_client.EthereumClient, error,
	) {
		if network != f.network {
			return nil, nil, errors.New("asked for another network")
		}
		configured, err := eth_client.NewRestrictedEthereumClient(configuredURL, 0, true)
		if err != nil {
			return nil, nil, err
		}
		archive, err := eth_client.NewRestrictedEthereumClient(archiveURL, 0, true)
		if err != nil {
			configured.Close()
			return nil, nil, err
		}
		return configured, archive, nil
	}
}

func (f *reanchorFixture) reanchor(t *testing.T, db *gorm.DB, anchor uint64, archiveURL string) (ReanchorResult, error) {
	t.Helper()
	return Reanchor(context.Background(), db, f.nodes(f.chain.PrunedURL()), ReanchorRequest{
		BlockchainID: f.network, Anchor: anchor, ArchiveURL: archiveURL, LogSpan: 7,
		Operator: "cli:oncall@example.com", Reason: reanchorReason,
	})
}

type reanchorState struct {
	Version       int64   `gorm:"column:version"`
	NextPosition  int64   `gorm:"column:next_position"`
	LastBlockHash string  `gorm:"column:last_block_hash"`
	LastError     *string `gorm:"column:last_error"`
	Stale         bool    `gorm:"column:scanner_stale"`
	Lag           *int64  `gorm:"column:scanner_lag"`
	Observed      *int64  `gorm:"column:observed_position"`
	Finalized     *int64  `gorm:"column:finalized_position"`
	Lease         *string `gorm:"column:lease_owner"`
	Blocks        int64   `gorm:"column:blocks"`
	Audits        int64   `gorm:"column:audits"`
}

func (f *reanchorFixture) state(t *testing.T) reanchorState {
	t.Helper()
	var state reanchorState
	if err := f.db.Raw(`
		SELECT version, next_position, last_block_hash, last_error, scanner_stale, scanner_lag, observed_position,
		       finalized_position, lease_owner,
		       (SELECT count(*) FROM chain_blocks WHERE blockchain_id = checkpoint.blockchain_id) AS blocks,
		       (SELECT count(*) FROM audit_events WHERE action = 'chain_sync_checkpoint.reanchor') AS audits
		  FROM chain_sync_checkpoints AS checkpoint WHERE id = ?`, f.checkpoint).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func (f *reanchorFixture) requireUntouched(t *testing.T) {
	t.Helper()
	if state := f.state(t); state.Version != 7 || state.NextPosition != reanchorTip+1 || state.Blocks != reanchorTip ||
		state.Audits != 0 {
		t.Fatalf("a refusal wrote something: %+v", state)
	}
}

func TestReanchorMovesAWedgedScannerPastAProvenEmptyGap(t *testing.T) {
	f := seedReanchor(t)
	var result ReanchorResult
	var err error
	// The CLI's database role: it must hold every grant the write needs.
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		result, err = f.reanchor(t, runtime, reanchorAnchor, f.chain.ArchiveURL())
	})
	if err != nil {
		t.Fatalf("re-anchor over an empty gap: %v", err)
	}

	state := f.state(t)
	if state.Version != 8 || state.NextPosition != reanchorAnchor+1 ||
		state.LastBlockHash != f.chain.Hash(reanchorAnchor).Hex() || state.LastError != nil || !state.Stale ||
		state.Lease != nil || state.Observed == nil || *state.Observed != 100 || state.Finalized == nil ||
		*state.Finalized != 98 || state.Lag == nil || *state.Lag != 100-reanchorAnchor {
		t.Fatalf("checkpoint after the re-anchor = %+v", state)
	}
	var anchor struct {
		ID         uuid.UUID `gorm:"column:id"`
		ParentHash string    `gorm:"column:parent_hash"`
		Status     string    `gorm:"column:status"`
		Finality   string    `gorm:"column:finality"`
		Metadata   string    `gorm:"column:metadata"`
	}
	if err := f.db.Raw(`
		SELECT block.id, block.parent_hash, block.status, block.finality, block.metadata::text AS metadata
		  FROM chain_blocks AS block
		  JOIN chain_sync_checkpoints AS checkpoint ON checkpoint.last_block_id = block.id
		 WHERE checkpoint.id = ? AND block.position = ? AND block.block_hash = ?`,
		f.checkpoint, reanchorAnchor, f.chain.Hash(reanchorAnchor).Hex()).Scan(&anchor).Error; err != nil {
		t.Fatal(err)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(anchor.Metadata), &metadata); err != nil {
		t.Fatalf("anchor metadata %q: %v", anchor.Metadata, err)
	}
	if anchor.ID != result.AnchorBlockID || anchor.ParentHash != f.chain.Hash(reanchorAnchor-1).Hex() ||
		anchor.Status != "canonical" || anchor.Finality != "finalized" || metadata["stream"] != chainevm.Stream ||
		metadata["bootstrap_anchor"] != true || metadata["reanchored_from"] != float64(reanchorTip+1) ||
		metadata[chainevm.TraceMethodKey] != "trace_block" {
		t.Fatalf("anchor block = %+v (result block %s)", anchor, result.AnchorBlockID)
	}
	if state.Blocks != reanchorTip+1 {
		t.Fatalf("blocks = %d: the door stores the anchor and nothing in the gap", state.Blocks)
	}

	var audited int64
	if err := f.db.Raw(`
		SELECT count(*) FROM audit_events
		 WHERE id = ? AND actor_id = 'cli:oncall@example.com' AND action = 'chain_sync_checkpoint.reanchor'
		   AND target_id = ? AND (before_state->>'next_position')::bigint = ?
		   AND before_state->>'last_error' = ? AND (after_state->>'next_position')::bigint = ?
		   AND metadata->>'reason' = ? AND (metadata->>'gap_from')::bigint = ? AND (metadata->>'gap_to')::bigint = ?
		   AND metadata->>'archive_host' = '127.0.0.1' AND (metadata->>'tracked_addresses')::int = 2
		   AND metadata->>'tracked_addresses_sha256' = ? AND metadata->'tokens' @> jsonb_build_array(lower(?))
		   AND metadata->>'log_control' LIKE 'the transfer of token % at block 8 (log 0)%'`,
		result.AuditEventID, f.checkpoint.String(), reanchorTip+1, chainevm.NodeHistoryUnavailable,
		reanchorAnchor+1, reanchorReason, reanchorTip+1, reanchorAnchor,
		addressDigest([]common.Address{f.deposit, f.treasury}), f.token.Hex()).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if audited != 1 {
		t.Fatalf("no audit row names the re-anchor and its proof (result %+v)", result)
	}
	// Two addresses x two ends x (native, nonce, one token); the gap [11, 90] in 7-block spans, from and to.
	if result.StateReads != 12 || result.LogCalls != 2*12 {
		t.Fatalf("state reads = %d, log calls = %d; want 12 and 24", result.StateReads, result.LogCalls)
	}
}

func TestReanchorRefusesAndWritesNothing(t *testing.T) {
	for name, scenario := range map[string]struct {
		prepare func(t *testing.T, f *reanchorFixture) (archiveURL string)
		anchor  uint64
		want    error
		names   string
	}{
		"a scanner failing on something else": {
			prepare: func(t *testing.T, f *reanchorFixture) string {
				testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_error = 'read_block_failed' WHERE id = ?`,
					f.checkpoint)
				return f.chain.ArchiveURL()
			},
			want: ErrNotWedged, names: `last recorded "read_block_failed"`,
		},
		"a scanner that is only behind": {
			prepare: func(t *testing.T, f *reanchorFixture) string {
				testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_error = NULL WHERE id = ?`, f.checkpoint)
				return f.chain.ArchiveURL()
			},
			want: ErrNotWedged, names: `last recorded ""`,
		},
		"a halted scanner": {
			prepare: func(t *testing.T, f *reanchorFixture) string {
				testutil.MustExec(t, f.db, `
					UPDATE chain_sync_checkpoints SET halted_at = now(), halt_reason = 'reorg_depth_exceeded' WHERE id = ?`,
					f.checkpoint)
				return f.chain.ArchiveURL()
			},
			want: ErrNotWedged, names: "is halted (reorg_depth_exceeded)",
		},
		"an anchor the scanner already holds": {
			prepare: func(_ *testing.T, f *reanchorFixture) string { return f.chain.ArchiveURL() },
			anchor:  reanchorTip, want: ErrAnchorNotAhead, names: "choose a finalized block at or above 11",
		},
		"an anchor the node has not finalized": {
			prepare: func(_ *testing.T, f *reanchorFixture) string { return f.chain.ArchiveURL() },
			anchor:  99, want: ErrAnchorNotFinalized, names: "finalized block 98 (head 100)",
		},
		"an archive of another chain": {
			prepare: func(_ *testing.T, f *reanchorFixture) string { return f.chain.Fork(0).ArchiveURL() },
			want:    ErrArchiveDisagrees, names: "on the configured node; check that -archive is an archive node",
		},
		"an archive that forked below the anchor": {
			prepare: func(_ *testing.T, f *reanchorFixture) string { return f.chain.Fork(50).ArchiveURL() },
			want:    ErrArchiveDisagrees, names: "on the configured node",
		},
		"a last block the chain no longer has": {
			prepare: func(t *testing.T, f *reanchorFixture) string {
				orphan := "0x" + strings.Repeat("ab", 32)
				testutil.MustExec(t, f.db, `
					UPDATE chain_blocks SET block_hash = ? WHERE blockchain_id = ? AND position = ?`,
					orphan, f.network, reanchorTip)
				testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET last_block_hash = ? WHERE id = ?`,
					orphan, f.checkpoint)
				return f.chain.ArchiveURL()
			},
			want: ErrArchiveDisagrees, names: "the scanner holds 0xabab",
		},
		"an endpoint without old state": {
			prepare: func(_ *testing.T, f *reanchorFixture) string { return f.chain.PrunedURL() },
			want:    nil, names: "missing trie node",
		},
		"a deposit in the gap": {
			prepare: func(_ *testing.T, f *reanchorFixture) string {
				f.chain.Credit(40, f.deposit, 7)
				return f.chain.ArchiveURL()
			},
			want: ErrGapNotEmpty, names: "native 0 -> 7",
		},
		"a send from the treasury in the gap": {
			prepare: func(_ *testing.T, f *reanchorFixture) string {
				f.chain.Send(60, f.treasury)
				return f.chain.ArchiveURL()
			},
			want: ErrGapNotEmpty, names: "nonce 0 -> 1",
		},
		"a token deposit in the gap": {
			prepare: func(_ *testing.T, f *reanchorFixture) string {
				f.chain.Transfer(30, f.token, f.foreign, f.deposit, 2)
				return f.chain.ArchiveURL()
			},
			want: ErrGapNotEmpty, names: "token " + strings.ToLower("0xaa8e23fb1079ea71e0a56f48a2aa51851d8433d0") + " 5 -> 7",
		},
		"a token in and out the same amount": {
			prepare: func(_ *testing.T, f *reanchorFixture) string {
				f.chain.Transfer(30, f.token, f.foreign, f.deposit, 2)
				f.chain.Transfer(31, f.token, f.deposit, f.foreign, 2)
				return f.chain.ArchiveURL()
			},
			want: ErrGapNotEmpty, names: "2 token transfer(s) touch a tracked address",
		},
		"an endpoint that answers every log query with nothing": {
			prepare: func(_ *testing.T, f *reanchorFixture) string {
				f.chain.HideLogs()
				return f.chain.ArchiveURL()
			},
			want: ErrLogControlFailed, names: "at block 8 (log 0",
		},
		"an endpoint that refuses eth_getLogs": {
			prepare: func(_ *testing.T, f *reanchorFixture) string {
				f.chain.Refuse("eth_getLogs", -32601, "the method eth_getLogs does not exist/is not available")
				return f.chain.ArchiveURL()
			},
			want: ErrLogControlFailed, names: `-32601 "the method eth_getLogs does not exist`,
		},
		"an endpoint that never answers": {
			prepare: func(_ *testing.T, f *reanchorFixture) string {
				f.chain.Stall("eth_getLogs")
				return f.chain.ArchiveURL()
			},
			want: ErrLogControlFailed, names: "the node did not answer within 500ms",
		},
		"an endpoint that limits the eth_getLogs range below -log-span": {
			prepare: func(_ *testing.T, f *reanchorFixture) string {
				f.chain.LimitLogRange(5)
				return f.chain.ArchiveURL()
			},
			want: nil, names: "set -log-span to its limit",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedReanchor(t)
			archiveURL := scenario.prepare(t, f)
			anchor := scenario.anchor
			if anchor == 0 {
				anchor = reanchorAnchor
			}
			_, err := f.reanchor(t, f.db, anchor, archiveURL)
			if err == nil || (scenario.want != nil && !errors.Is(err, scenario.want)) ||
				!strings.Contains(err.Error(), scenario.names) || !strings.Contains(err.Error(), "nothing was written") {
				t.Fatalf("error = %v, want %v naming %q and that nothing was written", err, scenario.want, scenario.names)
			}
			f.requireUntouched(t)
		})
	}
}

// What changes while the proof reads the archive is found under the checkpoint's lock, before anything is written.
func TestReanchorRefusesWhatChangedWhileTheProofRan(t *testing.T) {
	for name, scenario := range map[string]struct {
		change func(t *testing.T, f *reanchorFixture)
		want   error
	}{
		"the scanner read its block after all": {
			change: func(t *testing.T, f *reanchorFixture) {
				testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET version = version + 1 WHERE id = ?`,
					f.checkpoint)
			},
			want: ErrReanchorStateMoved,
		},
		"the scanner halted": {
			change: func(t *testing.T, f *reanchorFixture) {
				testutil.MustExec(t, f.db, `
					UPDATE chain_sync_checkpoints SET halted_at = now(), halt_reason = 'reorg_depth_exceeded' WHERE id = ?`,
					f.checkpoint)
			},
			want: ErrReanchorStateMoved,
		},
		"a token was listed": {
			change: func(t *testing.T, f *reanchorFixture) {
				testutil.MustExec(t, f.db, `
					INSERT INTO chain_assets (
						id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id
					) SELECT ?, blockchain_id, 'evm_erc20:0x2222222222222222222222222222222222222222', 'evm_erc20',
					         'atomic_integer', 6, '{"contract_address":"0x2222222222222222222222222222222222222222"}', 1,
					         coin_id
					    FROM chain_assets WHERE blockchain_id = ? AND standard = 'evm_erc20'`, uuid.New(), f.network)
			},
			want: ErrTrackedAddressesMoved,
		},
		"a deposit address was issued": {
			change: func(t *testing.T, f *reanchorFixture) {
				testutil.MustExec(t, f.db, `
					INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
					SELECT ?, '0x981c49419303C13fAEc9bcaB36146071eDAaD891', id, 2, 'm/44h/60h/0h/0/2', now(), now()
					  FROM wallet_meta WHERE blockchain_id = ?`, uuid.New(), f.network)
			},
			want: ErrTrackedAddressesMoved,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedReanchor(t)
			var once sync.Once
			f.chain.OnCall(func(method string) {
				if method == "eth_getLogs" {
					once.Do(func() { scenario.change(t, f) })
				}
			})
			_, err := f.reanchor(t, f.db, reanchorAnchor, f.chain.ArchiveURL())
			if !errors.Is(err, scenario.want) || !strings.Contains(err.Error(), "nothing was written") {
				t.Fatalf("error = %v, want %v", err, scenario.want)
			}
			var written int64
			if err := f.db.Raw(`
				SELECT (SELECT count(*) FROM chain_blocks WHERE blockchain_id = ? AND position = ?) +
				       (SELECT count(*) FROM audit_events WHERE action = 'chain_sync_checkpoint.reanchor')`,
				f.network, reanchorAnchor).Scan(&written).Error; err != nil {
				t.Fatal(err)
			}
			if state := f.state(t); written != 0 || state.NextPosition != reanchorTip+1 {
				t.Fatalf("a refused re-anchor wrote %d row(s); checkpoint %+v", written, state)
			}
		})
	}
}

// The terminal door names everything it did, and the operator is recorded as the terminal's.
func TestTheReanchorCommandNamesWhatItDid(t *testing.T) {
	f := seedReanchor(t)
	previous := ReanchorNodes
	ReanchorNodes = f.nodes(f.chain.PrunedURL())
	t.Cleanup(func() { ReanchorNodes = previous })
	var out strings.Builder
	err := Run(context.Background(), f.db, nil, &out, []string{"reanchor", "-chain", f.network.String(),
		"-anchor", strconv.Itoa(reanchorAnchor), "-archive", f.chain.ArchiveURL() + "/v1/secret-provider-key",
		"-log-span", "40", "-operator", "oncall@example.com", "-reason", reanchorReason})
	if err != nil {
		t.Fatalf("reanchor: %v\n%s", err, out.String())
	}
	for _, want := range []string{
		"waited on:       evm_node_history_unavailable",
		"last scanned:    block 10 " + f.chain.Hash(reanchorTip).Hex(),
		"anchor:          block 90 " + f.chain.Hash(reanchorAnchor).Hex(),
		"finalized on the configured node (finalized 98, head 100), the same on 127.0.0.1",
		"gap skipped:     [11, 90], 80 blocks",
		"2 tracked address(es)",
		"4 eth_getLogs call(s) in 40-block spans",
		"next position 11 -> 91",
		"The scanner reads block 91",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output does not name %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "secret-provider-key") {
		t.Fatalf("the output printed the archive URL's key:\n%s", out.String())
	}
	var actor string
	if err := f.db.Raw(`SELECT actor_id FROM audit_events WHERE action = 'chain_sync_checkpoint.reanchor'`).
		Scan(&actor).Error; err != nil || actor != "cli:oncall@example.com" {
		t.Fatalf("audit actor = %q (%v)", actor, err)
	}
}
