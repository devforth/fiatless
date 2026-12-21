// Package sqlfrag holds SQL fragments several queries embed verbatim; each names the alias it expects.
//
// Only constants, column or alias names and typed ids or numbers (a uuid.UUID, a *big.Int) are spliced into SQL text;
// a text value is bound as a parameter, a list of them as one text[] (TextArray, with = ANY(?::text[])).
package sqlfrag

import "strings"

// TextArray is a text[] literal to bind as one parameter (?::text[]): every element quoted, so an address with a
// comma or a quote stays one element.
func TextArray(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, `"`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value)+`"`)
	}
	return "{" + strings.Join(quoted, ",") + "}"
}

// Must stay in step with public.canonical_checkpoint_admits_spend, the payout reservation guard's rule.
// The weaker gate in solanaoutbound differs on purpose.
// A scanner fewer blocks behind its node than the confirmation count has seen every block the policy confirms.
const HealthyCheckpoint = `checkpoint.version > 0
	AND checkpoint.next_position > 0
	AND checkpoint.last_block_id IS NOT NULL
	AND checkpoint.last_block_hash IS NOT NULL
	AND btrim(checkpoint.last_block_hash) <> ''
	AND checkpoint.node_heads_observed_at IS NOT NULL
	AND checkpoint.last_successful_scan_at IS NOT NULL
	AND checkpoint.scanner_stale IS FALSE
	AND public.scanner_lag_within_confirmations(checkpoint.blockchain_id, checkpoint.scanner_lag)
	AND checkpoint.halted_at IS NULL
	AND checkpoint.halt_reason IS NULL
	AND checkpoint.last_error IS NULL`

// Every claim of new money work: a point-in-time recovery holds it, unspent (the gate before the trigger's refusal).
const NoRecoveryHold = `NOT (SELECT public.recovery_hold_open())`

// Every payout claim too: an operator's hold on new sends (Hold sends) keeps payouts queued, requests open.
const NoPayoutSendHold = `NOT EXISTS (SELECT 1 FROM public.payout_send_holds)`

// The incidents public.payout_repeats_outflow reads (alias incident), less one an operator said paid no payout; their
// transactions' effects in the incident's asset, by key alone (OFFSET 0) whatever the statistics say (alias moved); and
// the asset's issuer, if any.
const (
	RepeatIncidents = ` FROM treasury_incidents AS incident
	 WHERE incident.kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed')
	   AND NOT incident.paid_no_payout`
	repeatMoves = ` FROM (SELECT incident.chain_transaction_id, incident.chain_asset_id` + RepeatIncidents + `) AS incident
	 CROSS JOIN LATERAL (SELECT event.id FROM chain_events AS event
	        WHERE event.chain_transaction_id = incident.chain_transaction_id OFFSET 0) AS event
	 CROSS JOIN LATERAL (SELECT moved.amount, moved.address FROM chain_effects AS moved
	        WHERE moved.event_id = event.id AND moved.chain_asset_id = incident.chain_asset_id OFFSET 0) AS moved`
	repeatIssuers = ` FROM (SELECT incident.chain_asset_id` + RepeatIncidents + `) AS incident
	 JOIN chain_assets AS asset ON asset.id = incident.chain_asset_id
	 CROSS JOIN LATERAL (SELECT asset.identity ->> 'issuer' AS address) AS issuer
	 WHERE issuer.address IS NOT NULL`
)

// Every payout claim and its mirrors: the payout (alias) repeats no outflow, public.payout_repeats_outflow, asked only
// of a payout whose asset, amount and destination an incident's transaction moved, or paid to that asset's issuer
// ('paid' needs one or the other). The arrays are read once per statement, so a scan of many payouts asks it of few.
func NoRepeatHold(payout string) string {
	return `(` + payout + `.chain_asset_id <> ALL (ARRAY(SELECT incident.chain_asset_id` + RepeatIncidents + `))
	OR (` + payout + `.amount <> ALL (ARRAY(SELECT abs(moved.amount)` + repeatMoves + `))
	    OR lower(` + payout + `.destination_address) <> ALL (ARRAY(SELECT lower(moved.address)` + repeatMoves + `)))
	   AND ` + payout + `.destination_address <> ALL (ARRAY(SELECT issuer.address` + repeatIssuers + `))
	OR NOT public.payout_repeats_outflow(` + payout + `.id))`
}

// The Tron lane's token hold over its fee limit (alias held) still holds: unlapsed, and its own payout still waits. A
// subquery, never a join: each hold reads its payout by key whatever the statistics say.
const FeeLimitHoldActive = `(held.held_until > clock_timestamp()
	AND (SELECT holder.status FROM withdrawals AS holder WHERE holder.id = held.withdrawal_id) IN ('queued', 'signing'))`

// How long a payout lane's treasury_payout_headroom row names waits: past every lane's run, and a payout it holds back
// stays due, so its lane writes the row again first; a lane that stopped reading names nothing.
const TreasuryHeadroomFresh = "5 minutes"

// The payout or gas top-up (alias) waits for treasury funds as its Tron or EVM lane last read them: above what the
// treasury can fund, within what the ledger covers.
func TreasuryShort(payout string) string {
	return `EXISTS (SELECT 1 FROM treasury_payout_headroom AS headroom
	 WHERE headroom.blockchain_id = ` + payout + `.blockchain_id AND headroom.chain_asset_id = ` + payout + `.chain_asset_id
	   AND ` + payout + `.kind <> 'sweep'
	   AND ` + payout + `.amount > headroom.fundable AND ` + payout + `.amount <= headroom.covered
	   AND headroom.read_at > clock_timestamp() - interval '` + TreasuryHeadroomFresh + `')`
}

// Every attempt spent, outside a recovery: during one the last may have paid after the point, so its match door decides.
const WithdrawalExhausted = `(withdrawal.attempt_count >= withdrawal.max_attempts AND ` + NoRecoveryHold + `)`

// What a recovery's readings wait past after it opens: a Tron payout send has landed by then or never will.
const RecoveryReadMargin = "5 minutes"

// No lane of ours signed, settled or linked alias transaction.
const NoLaneOfOursMade = `NOT EXISTS (
		                 SELECT 1 FROM signed_transaction_intents intent
		                  WHERE intent.blockchain_id = transaction.blockchain_id AND intent.tx_hash = transaction.tx_hash)
		             AND NOT EXISTS (
		                 SELECT 1 FROM bitcoin_sweep_intents intent
		                  WHERE intent.blockchain_id = transaction.blockchain_id AND intent.txid = transaction.tx_hash)
		             AND NOT EXISTS (
		                 SELECT 1 FROM withdrawals withdrawal WHERE withdrawal.chain_transaction_id = transaction.id)
		             AND NOT EXISTS (
		                 SELECT 1 FROM bitcoin_sweep_transaction_links link WHERE link.chain_transaction_id = transaction.id)`

// The internal move (a sweep or a gas top-up) whose signed intent names the transaction id expression: its sender (a
// top-up's is the treasury) and receiver, as effects spell them; no row for any other transaction. The intent is written
// before the send, so a first confirmation reads it. Each step by key, fenced.
func InternalMoveLeg(transaction string) string {
	return `SELECT public.effect_address_spelling(runtime.namespace, COALESCE(moved.source_address, signer.main_address))
	       AS source, public.effect_address_spelling(runtime.namespace, moved.destination_address) AS destination
	  FROM (SELECT landed.blockchain_id, landed.tx_hash FROM chain_transactions AS landed
	         WHERE landed.id = ` + transaction + ` OFFSET 0) AS landed
	 CROSS JOIN LATERAL (SELECT intent.withdrawal_id, intent.blockchain_id FROM signed_transaction_intents AS intent
	        WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
	 CROSS JOIN LATERAL (SELECT moved.blockchain_id, moved.kind, moved.source_address, moved.destination_address
	          FROM withdrawals AS moved WHERE moved.id = intent.withdrawal_id OFFSET 0) AS moved
	 CROSS JOIN LATERAL (SELECT signer.main_address FROM chain_signer_bindings AS signer
	        WHERE signer.blockchain_id = landed.blockchain_id OFFSET 0) AS signer
	  LEFT JOIN LATERAL (SELECT runtime.namespace FROM chain_runtime_identities AS runtime
	        WHERE runtime.blockchain_id = landed.blockchain_id OFFSET 0) AS runtime ON true
	 WHERE intent.blockchain_id = landed.blockchain_id AND moved.blockchain_id = landed.blockchain_id
	   AND moved.kind <> 'payout'
	 LIMIT 1`
}

// Alias transaction moved coins out of an active customer address of ours into the treasury, and no lane of ours made it
// (a reused seed's earlier sweep, a move made outside the install): the ledger posts its treasury leg beside the
// customer's (the treasury branch), so the amounts carry that leg too, as a sweep's do. Asked once per transaction from
// its kept movements by key, inside a CASE so no plan reads its effects or the lanes' tables first: probing each listed
// airdrop's effects for a customer's debit took the merchant API's page past its wait.
const OutsideTransferIntoTheTreasury = `CASE WHEN EXISTS (
	    SELECT 1 FROM treasury_funding_networks AS treasury
	      JOIN chain_assets AS asset ON asset.blockchain_id = treasury.blockchain_id
	      JOIN wallet_movements AS credit
	        ON credit.wallet_id = treasury.wallet_id AND credit.chain_asset_id = asset.id
	       AND credit.chain_transaction_id = transaction.id
	     WHERE treasury.blockchain_id = transaction.blockchain_id AND credit.amount > 0)
	THEN EXISTS (
	    SELECT 1 FROM wallet_movements AS debit
	      JOIN deposit_wallets AS deposit ON deposit.wallet_id = debit.wallet_id
	     WHERE debit.chain_transaction_id = transaction.id AND debit.amount < 0
	       AND deposit.blockchain_id = transaction.blockchain_id AND deposit.status = 'active')
	 AND ` + NoLaneOfOursMade + `
	ELSE false END`

// Alias effect is the treasury's leg of alias transaction, which OutsideTransferIntoTheTreasury admits: money from
// outside stays out.
const TreasuryLegOfAnOutsideTransfer = `effect.wallet_id IS NULL AND effect.kind <> 'fee'
	AND EXISTS (SELECT 1 FROM treasury_funding_networks AS treasury
	             WHERE treasury.blockchain_id = transaction.blockchain_id AND treasury.address = effect.address)`

// Coins the Bitcoin treasury's history still owes the UTXO set of alias cursor's network: the main wallet's walk is not
// completed (it completes with its last walk job), or the UTXO ingester has not replayed every page imported.
const BitcoinTreasuryHistoryOwed = `(cursor.replay_position < cursor.next_position OR EXISTS (
	SELECT 1 FROM wallet_meta AS treasury_meta
	 WHERE treasury_meta.blockchain_id = cursor.blockchain_id AND treasury_meta.history_sync_status <> 'completed'))`

// Bitcoin's deposits are coins, owed a consolidation while available at a deposit address, on a network whose lane
// opened a run. A run begun after one arrived that signed under the 200-input limit left it out on purpose (not
// worth its fee, history pending, a coinbase maturing); a full run did not. Ages from confirmation, last 7 days.
const BitcoinUnsweptDeposits = `
SELECT lane.blockchain_id::text AS network_id, lane.asset_id::text AS asset_id,
       extract(epoch FROM clock_timestamp() - min(creator.confirmed_at)) AS seconds
  FROM (SELECT run.blockchain_id, native.id AS asset_id, max(run.created_at) FILTER (WHERE roomy.yes) AS room_at
          FROM bitcoin_sweep_runs AS run
          JOIN chain_assets AS native ON native.blockchain_id = run.blockchain_id AND native.standard = 'native'
         CROSS JOIN LATERAL (
             SELECT EXISTS (SELECT 1 FROM bitcoin_sweep_intents AS version
                             WHERE version.run_id = run.id AND version.input_count < 200) AS yes) AS roomy
         GROUP BY run.blockchain_id, native.id) AS lane
  JOIN bitcoin_utxos AS coin ON coin.blockchain_id = lane.blockchain_id
  -- Fenced, by key alone: a join on the network, or a state test the confirmed index answers, let stale statistics
  -- read every confirmed transaction once per coin.
  CROSS JOIN LATERAL (
      SELECT creator.confirmed_at, creator.state FROM chain_transactions AS creator
       WHERE creator.id = coin.chain_transaction_id
      OFFSET 0) AS creator
 WHERE coin.status = 'available' AND creator.state = 'confirmed'
   AND coin.created_at > now() - interval '7 days'
   AND (lane.room_at IS NULL OR coin.created_at > lane.room_at)
   AND EXISTS (
       SELECT 1 FROM deposit_wallets AS deposit
        WHERE deposit.address = coin.address AND deposit.blockchain_id = coin.blockchain_id)
 GROUP BY lane.blockchain_id, lane.asset_id`

// customer_payments' rule for a credit in asset, verbatim: one of the network's wallets signed it, pays in it with no
// signer (Bitcoin), or ends its live (non-orphaned) events with less of asset. eip155's lower() arms use
// idx_wallets_lower_address. The transaction's events by key, each one's effects by key alone (OFFSET 0: the asset
// filtered outside, or stale statistics read the asset's whole history per payment), and a wallet only per spender.
func SentByOwnWallet(transaction, asset string) string {
	return SentByOwnWalletAmong(transaction, asset, "chain_events")
}

// SentByOwnWallet over events, a CTE of the transaction's events: an EXISTS on stale statistics scanned the table.
func SentByOwnWalletAmong(transaction, asset, events string) string {
	return `(` + ownWallet(transaction, transaction+`.sender_address`) + `
		OR (` + transaction + `.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM ` + events + ` AS spent_event
			 CROSS JOIN LATERAL (
			       SELECT spent.address, spent.amount, spent.blockchain_id FROM chain_effects AS spent
			        WHERE spent.event_id = spent_event.id
			       OFFSET 0) AS spent
			 WHERE spent_event.chain_transaction_id = ` + transaction + `.id
			   AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
			   AND ` + ownWallet(transaction, `spent.address`) + `))
		OR EXISTS (
			SELECT 1 FROM (
			       SELECT spent.address FROM ` + events + ` AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = ` + transaction + `.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = ` + asset + `
			          AND spent_event.status <> 'orphaned'
			        GROUP BY spent.address
			       HAVING sum(spent.amount) < 0) AS spender
			 WHERE ` + ownWallet(transaction, `spender.address`) + `))`
}

// SentByOwnWallet's verdict on the payment and asset as its latest confirmation stored it, read by key while it stays
// confirmed; asked of the payment's transfers where none is stored, and before a re-inclusion confirms.
func OwnSpend(transaction, asset string) string {
	return OwnSpendAmong(transaction, asset, "chain_events")
}

// OwnSpend asked of events, a CTE of the transaction's events, where none is stored (SentByOwnWalletAmong).
func OwnSpendAmong(transaction, asset, events string) string {
	return `COALESCE((
		SELECT verdict.sent_by_own_wallet FROM own_spend_verdicts AS verdict
		 WHERE verdict.chain_transaction_id = ` + transaction + `.id AND verdict.chain_asset_id = ` + asset + `
		   AND ` + transaction + `.state = 'confirmed'),
		` + SentByOwnWalletAmong(transaction, asset, events) + `)`
}

// OwnSpend led by the verdict kept while the transaction is pending (KeepPendingOwnSpends), read by key.
func PendingOwnSpend(transaction, asset string) string {
	return `COALESCE((
		SELECT (kept.verdicts ->> ` + asset + `::text)::boolean FROM pending_own_spend_verdicts AS kept
		 WHERE kept.chain_transaction_id = ` + transaction + `.id
		   AND ` + transaction + `.state IN ('detected', 'confirming')),
		` + OwnSpend(transaction, asset) + `)`
}

// Stores SentByOwnWallet's verdict on each asset the transactions filter picks (alias payment) move. The assets come
// as an array, which the planner counts as a few: a default estimate of hundreds read every wallet to hash them. The
// payment's events come from a CTE: on stale statistics the test's EXISTS read every event of the network.
func JudgeOwnSpends(filter string) string {
	return judgedOwnSpends("chain_transactions AS payment", filter) + StoreOwnSpends("judged")
}

// One ? (a uuid[]): keeps, one row a transaction, SentByOwnWallet's verdict on each asset moved by each pending one
// among them that has none kept. A kept row is current: forget_pending_own_spends drops one whose inputs changed. Read
// by key from the array: beside the state, a key array walked every pending transaction.
var KeepPendingOwnSpends = judgedOwnSpends(`(SELECT DISTINCT wanted.id FROM unnest(?::uuid[]) AS wanted (id)) AS wanted
     CROSS JOIN LATERAL (
           SELECT payment.id, payment.blockchain_id, payment.state, payment.sender_address
             FROM chain_transactions AS payment WHERE payment.id = wanted.id
           OFFSET 0) AS payment`, `payment.state IN ('detected', 'confirming') AND NOT EXISTS (
           SELECT 1 FROM pending_own_spend_verdicts AS kept WHERE kept.chain_transaction_id = payment.id
           OFFSET 0)`) + `INSERT INTO pending_own_spend_verdicts (chain_transaction_id, verdicts)
SELECT chain_transaction_id, jsonb_object_agg(chain_asset_id::text, own) FROM judged GROUP BY chain_transaction_id
ON CONFLICT (chain_transaction_id) DO NOTHING`

// The judged CTE: SentByOwnWallet's verdict on each asset each payment (from payments) the filter picks moves.
func judgedOwnSpends(payments, filter string) string {
	return `WITH judged AS (
    SELECT payment.id AS chain_transaction_id, moved.chain_asset_id,
           (WITH spent_event AS MATERIALIZED (
                 SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status
                   FROM chain_events AS event WHERE event.chain_transaction_id = payment.id)
            SELECT ` + SentByOwnWalletAmong("payment", "moved.chain_asset_id", "spent_event") + `) AS own
      FROM ` + payments + `
     CROSS JOIN LATERAL unnest(ARRAY(
           SELECT DISTINCT effect.chain_asset_id
             FROM chain_events AS event
            CROSS JOIN LATERAL (
                  SELECT effect.chain_asset_id FROM chain_effects AS effect WHERE effect.event_id = event.id
                  OFFSET 0) AS effect
            WHERE event.chain_transaction_id = payment.id)) AS moved (chain_asset_id)
     WHERE ` + filter + `
)
`
}

// Stores the verdicts a relation holds (chain_transaction_id, chain_asset_id, own), replacing a different one.
func StoreOwnSpends(verdicts string) string {
	return `INSERT INTO own_spend_verdicts AS stored (chain_transaction_id, chain_asset_id, sent_by_own_wallet)
SELECT chain_transaction_id, chain_asset_id, own FROM ` + verdicts + `
ON CONFLICT (chain_transaction_id, chain_asset_id) DO UPDATE SET sent_by_own_wallet = EXCLUDED.sent_by_own_wallet
 WHERE stored.sent_by_own_wallet IS DISTINCT FROM EXCLUDED.sent_by_own_wallet`
}

func ownWallet(transaction, address string) string {
	return `(EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = ` + transaction + `.blockchain_id
			   AND own.address = ` + address + `)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = ` + transaction + `.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = ` + transaction + `.blockchain_id
			   AND lower(own.address) = lower(` + address + `))))`
}

// Per network, what the native ledger account can still hold (posted less active holds); filter is on account.
func NativeHoldable(filter string) string {
	return `SELECT account.blockchain_id,
	       (COALESCE((SELECT balance.posted FROM ledger_account_balances AS balance
	                   WHERE balance.ledger_account_id = account.id), 0)
	      - COALESCE((SELECT sum(hold.amount) FROM active_ledger_holds AS hold
	                   WHERE hold.ledger_account_id = account.id), 0))
	       * power(10::numeric, asset.decimals) AS atomic
	  FROM ledger_accounts AS account
	  JOIN chain_assets AS asset ON asset.id = account.chain_asset_id AND asset.blockchain_id = account.blockchain_id
	 WHERE account.status = 'active' AND asset.standard = 'native' AND ` + filter
}

// NativeHoldable at the network (SQL), every network's read once per statement (uncorrelated, an InitPlan): correlated,
// a sweep claim read every hold of the network for each sweep it walked. Summed per network: jsonb_object_agg keeps
// one value of a repeated key.
func NativeHoldableOf(network string) string {
	return `COALESCE(((SELECT jsonb_object_agg(holdable.blockchain_id::text, holdable.atomic) FROM (
		SELECT native.blockchain_id, sum(native.atomic) AS atomic FROM (` + NativeHoldable("TRUE") + `) AS native
		 GROUP BY native.blockchain_id) AS holdable) ->> (` + network + `)::text)::numeric, 0)`
}

// Per network with queued sweeps, how many wait on a fee ceiling the ledger cannot hold (the native-funds gauge), as
// the sweep claims gate on it.
var SweepsWaitingForNativeFunds = `
WITH holdable AS MATERIALIZED (` + NativeHoldable("TRUE") + `)
SELECT sweep.blockchain_id::text AS network_id,
       count(*) FILTER (WHERE sweep.max_fee_atomic > COALESCE(holdable.atomic, 0))::float8 AS items
  FROM withdrawals AS sweep
  LEFT JOIN holdable ON holdable.blockchain_id = sweep.blockchain_id
 WHERE sweep.kind = 'sweep' AND sweep.status = 'queued'
 GROUP BY sweep.blockchain_id
 ORDER BY sweep.blockchain_id`

// One ? for the network id: admissions hold it shared, and a scanner starts a step only if it can take it alone.
// Both sides must compute it identically, so it never changes.
const AdmissionLockKey = `hashtextextended('fiatless:asset_admission:' || ?::text, 0)`

// A network's name for people, the chain's then a test network's own ("Ethereum Sepolia"): listNetworks answers it and
// the start-over door has it typed back. network is the blockchains alias.
func NetworkName(network string) string {
	return `CASE WHEN ` + network + `.network IS NULL OR ` + network + `.network IN ('MAINNET', 'EVM') THEN ` + network +
		`.name ELSE ` + network + `.name || ' ' || initcap(` + network + `.network) END`
}
