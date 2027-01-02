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

// The incidents public.payout_repeats_outflow reads (alias incident), less one an operator said paid no payout; and
// their transactions' effects in the incident's asset, by key alone (OFFSET 0) whatever the statistics say (alias moved).
const (
	RepeatIncidents = ` FROM treasury_incidents AS incident
	 WHERE incident.kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed', 'confirmed_payout_failed')
	   AND NOT incident.paid_no_payout`
	repeatMoves = ` FROM (SELECT incident.chain_transaction_id, incident.chain_asset_id` + RepeatIncidents + `) AS incident
	 CROSS JOIN LATERAL (SELECT event.id FROM chain_events AS event
	        WHERE event.chain_transaction_id = incident.chain_transaction_id OFFSET 0) AS event
	  JOIN LATERAL (SELECT moved.chain_asset_id, moved.amount, moved.address FROM chain_effects AS moved
	        WHERE moved.event_id = event.id OFFSET 0) AS moved ON moved.chain_asset_id = incident.chain_asset_id`
)

// Every claim and its mirrors: the withdrawal (alias) repeats no outflow, public.payout_repeats_outflow, asked only of
// one whose asset, amount and destination an incident's transaction moved ('paid' needs them) or a failed withdrawal
// has. The arrays are read once per statement and the failed one by key alone (OFFSET 0), so a scan of many payouts asks
// it of few. Merchant payouts alone: a gas top-up sent twice stays on an address of ours and lowers the next one, and a
// sweep leaves one.
func NoRepeatHold(withdrawal string) string {
	return `(` + withdrawal + `.kind <> 'payout'
	OR (` + withdrawal + `.chain_asset_id <> ALL (ARRAY(SELECT incident.chain_asset_id` + RepeatIncidents + `))
	 OR ` + withdrawal + `.amount <> ALL (ARRAY(SELECT abs(moved.amount)` + repeatMoves + `))
	 OR lower(` + withdrawal + `.destination_address) <> ALL (ARRAY(SELECT lower(moved.address)` + repeatMoves + `)))
	AND NOT EXISTS (
	    SELECT 1 FROM withdrawals AS failed
	     WHERE failed.blockchain_id = ` + withdrawal + `.blockchain_id AND failed.chain_asset_id = ` + withdrawal + `.chain_asset_id
	       AND failed.amount = ` + withdrawal + `.amount
	       AND lower(failed.destination_address) = lower(` + withdrawal + `.destination_address)
	       AND failed.status = 'failed' OFFSET 0)
	OR NOT public.payout_repeats_outflow(` + withdrawal + `.id))`
}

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

// Every attempt spent, outside a recovery: during one the last may have paid after the point, so its accept decides. One a
// transaction may have paid already is a person's to end.
var WithdrawalExhausted = `(withdrawal.attempt_count >= withdrawal.max_attempts AND ` + NoRecoveryHold + `
	AND ` + NoRepeatHold("withdrawal") + `)`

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

// ReorgBroughtSince is true for a transaction at position, first stored at stored, that came after since in a block a
// reorg replaced after since; an old payment a history walk stores late is none. SQL expressions all; the block is read
// by its key (OFFSET 0 keeps the probe from hashing every block).
func ReorgBroughtSince(since, network, position, stored string) string {
	return `(` + stored + ` > ` + since + ` AND EXISTS (
	    SELECT 1 FROM chain_blocks AS replaced
	     WHERE replaced.blockchain_id = ` + network + ` AND replaced.position = ` + position + `
	       AND replaced.status = 'orphaned' AND replaced.updated_at > ` + since + ` OFFSET 0))`
}

// CountedThrough is the last position a Count of the asset took in, -1 with none, for that transaction: a Count never
// saw what a reorg brought since.
func CountedThrough(network, asset, position, stored string) string {
	return `COALESCE((
	    SELECT max(pin.position) FROM treasury_counts AS pin
	     WHERE pin.blockchain_id = ` + network + ` AND pin.chain_asset_id = ` + asset + `
	       AND NOT ` + ReorgBroughtSince("pin.created_at", network, position, stored) + `), -1)`
}

// The internal move (a sweep or a gas top-up) whose signed intent names the transaction id expression: its sender (a
// top-up's is the treasury) and receiver, as effects spell them; no row for any other transaction. A held payment sent
// to the shop's address reaches nobody of ours: the treasury stands there, as it may pay the fee. The intent is written
// before the send, so a first confirmation reads it. Each step by key, fenced.
func InternalMoveLeg(transaction string) string {
	return `SELECT public.effect_address_spelling(runtime.namespace, COALESCE(moved.source_address, signer.main_address))
	       AS source, public.effect_address_spelling(runtime.namespace, CASE WHEN moved.payment_hold_id IS NULL
	       THEN moved.destination_address ELSE signer.main_address END) AS destination
	  FROM (SELECT landed.blockchain_id, landed.tx_hash FROM chain_transactions AS landed
	         WHERE landed.id = ` + transaction + ` OFFSET 0) AS landed
	 CROSS JOIN LATERAL (SELECT intent.withdrawal_id, intent.blockchain_id FROM signed_transaction_intents AS intent
	        WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
	 CROSS JOIN LATERAL (SELECT moved.blockchain_id, moved.kind, moved.source_address, moved.destination_address,
	               moved.payment_hold_id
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

// OpenHolds reads, as held, the deposit wallet's payments (an SQL expression) that wait for the shop's answer; one a
// reorg took holds nothing, one confirming again does. Every automatic move from a customer address asks it, a permit
// or an energy delegation too. Each step is by key alone (OFFSET 0), whatever the statistics say.
func OpenHolds(depositWallet string) string {
	return `(SELECT hold.chain_asset_id, hold.amount, hold.chain_transaction_id, hold.status FROM payment_holds AS hold
	         WHERE hold.deposit_wallet_id = ` + depositWallet + ` AND hold.status IN ('waiting', 'needs_approval', 'sending')
	        OFFSET 0) AS held` + HeldPaymentStands
}

// HeldPaymentStands leaves out the holds of alias held whose payment a reorg took: nobody can answer them.
const HeldPaymentStands = `
	 CROSS JOIN LATERAL (
	       SELECT payment.state FROM chain_transactions AS payment WHERE payment.id = held.chain_transaction_id
	       OFFSET 0) AS payment
	 WHERE payment.state <> 'reverted'`

// AnotherPaymentWaits says a payment at the deposit wallet (an SQL expression) waits for an answer: nothing there moves,
// a payment the shop sent away neither.
func AnotherPaymentWaits(depositWallet string) string {
	return `EXISTS (SELECT 1 FROM ` + OpenHolds(depositWallet) + ` AND held.status <> 'sending')`
}

// HeldCredit is what the payment of alias hold brings its address in its coin, as the chain says now.
func HeldCredit(hold string) string {
	return `COALESCE((
	       SELECT sum(credit.amount)
	         FROM (SELECT event.id FROM chain_events AS event
	                WHERE event.chain_transaction_id = ` + hold + `.chain_transaction_id AND event.status = 'canonical'
	               OFFSET 0) AS event
	        CROSS JOIN LATERAL (SELECT effect.amount, effect.wallet_id, effect.chain_asset_id, effect.kind
	                FROM chain_effects AS effect WHERE effect.event_id = event.id OFFSET 0) AS credit
	        WHERE credit.chain_asset_id = ` + hold + `.chain_asset_id AND credit.kind <> 'fee' AND credit.wallet_id = (
	              SELECT deposit.wallet_id FROM deposit_wallets AS deposit
	               WHERE deposit.id = ` + hold + `.deposit_wallet_id)), 0)`
}

// MoneyLeft says the coin left the address of alias hold after its payment by a transaction that is no other move of
// ours: a send of this very payment that landed after it was given up, or one the install did not sign. Each step by
// key (OFFSET 0), the address's outgoing effects first.
func MoneyLeft(hold string) string {
	return `EXISTS (
	       SELECT 1
	         FROM (SELECT payment.inclusion_position AS position, deposit.wallet_id
	                 FROM chain_transactions AS payment, deposit_wallets AS deposit
	                WHERE payment.id = ` + hold + `.chain_transaction_id AND deposit.id = ` + hold + `.deposit_wallet_id
	               OFFSET 0) AS paid
	        CROSS JOIN LATERAL (SELECT effect.event_id FROM chain_effects AS effect
	                WHERE effect.wallet_id = paid.wallet_id AND effect.chain_asset_id = ` + hold + `.chain_asset_id
	                  AND effect.amount < 0 AND effect.kind = 'balance_delta' OFFSET 0) AS debit
	        CROSS JOIN LATERAL (SELECT event.chain_transaction_id, event.block_position, event.status
	                FROM chain_events AS event WHERE event.id = debit.event_id OFFSET 0) AS event
	        CROSS JOIN LATERAL (SELECT spent.blockchain_id, spent.tx_hash, spent.state FROM chain_transactions AS spent
	                WHERE spent.id = event.chain_transaction_id OFFSET 0) AS spent
	        WHERE event.status = 'canonical' AND event.block_position >= paid.position AND spent.state <> 'reverted'
	          AND event.chain_transaction_id <> ` + hold + `.chain_transaction_id
	          AND NOT EXISTS (
	              SELECT 1 FROM (SELECT intent.withdrawal_id, intent.blockchain_id FROM signed_transaction_intents AS intent
	                              WHERE intent.tx_hash = spent.tx_hash OFFSET 0) AS intent
	               CROSS JOIN LATERAL (SELECT moved.payment_hold_id FROM withdrawals AS moved
	                              WHERE moved.id = intent.withdrawal_id OFFSET 0) AS moved
	               WHERE intent.blockchain_id = spent.blockchain_id
	                 AND moved.payment_hold_id IS DISTINCT FROM ` + hold + `.id)
	          AND NOT EXISTS (
	              SELECT 1 FROM (SELECT intent.run_id FROM bitcoin_sweep_intents AS intent
	                              WHERE intent.blockchain_id = spent.blockchain_id AND intent.txid = spent.tx_hash
	                             OFFSET 0) AS intent
	               CROSS JOIN LATERAL (SELECT run.payment_hold_id FROM bitcoin_sweep_runs AS run
	                              WHERE run.id = intent.run_id OFFSET 0) AS run
	               WHERE run.payment_hold_id IS DISTINCT FROM ` + hold + `.id))`
}

// ReturnMayGo says alias withdrawal, a held payment on its way to the address the shop named, may leave now: the answer
// stands and names this address and tag, the payment is confirmed and still brings at least this much, no more than was
// held, the money has not left, and no other payment at the address waits.
func ReturnMayGo(withdrawal string) string {
	return answerStands(withdrawal+".payment_hold_id", withdrawal+".destination_address", withdrawal+".destination_tag", `
	          AND `+withdrawal+`.amount <= answer.amount AND `+withdrawal+`.amount <= `+HeldCredit("answer")+`
	          AND NOT `+MoneyLeft("answer"))
}

// BitcoinReturnMayGo asks the same for alias run, a Bitcoin sweep run of a held payment. How much goes, and whether it
// left, its coins say: they are the payment's own outputs.
func BitcoinReturnMayGo(run string) string {
	return answerStands(run+".payment_hold_id", run+".treasury_address", "NULL", "")
}

// OpenHolds calls its own rows hold, so the answer has another name.
func answerStands(hold, address, tag, also string) string {
	return `EXISTS (
	       SELECT 1
	         FROM (SELECT * FROM payment_holds AS one WHERE one.id = ` + hold + `
	               OFFSET 0) AS answer
	        CROSS JOIN LATERAL (SELECT payment.state FROM chain_transactions AS payment
	                WHERE payment.id = answer.chain_transaction_id OFFSET 0) AS payment
	        WHERE answer.status = 'sending' AND payment.state = 'confirmed'
	          AND answer.destination_address = ` + address + `
	          AND answer.destination_tag IS NOT DISTINCT FROM ` + tag + also + ` AND NOT ` +
		AnotherPaymentWaits("answer.deposit_wallet_id") + `)`
}

// LastRelease is when the shop last answered for a payment at the deposit wallet (an SQL expression) that waits no
// longer, released or sent away: nothing there could be swept before it. One index row per status.
func LastRelease(depositWallet string) string {
	last := func(status string) string {
		return `(SELECT max(hold.answered_at) FROM payment_holds AS hold
	          WHERE hold.deposit_wallet_id = ` + depositWallet + ` AND hold.status = '` + status + `')`
	}
	return `GREATEST(` + last("released") + `, ` + last("returned") + `)`
}

// WalletEffects reads, as effect, event and chain_tx, the wallet's effects of the asset with their events and
// transactions, each by its key: a flat join read every confirmed transaction of the network once per wallet.
func WalletEffects(wallet, asset string) string {
	return `(SELECT effect.id, effect.amount, effect.kind, effect.address, effect.event_id FROM chain_effects AS effect
	         WHERE effect.wallet_id = ` + wallet + ` AND effect.chain_asset_id = ` + asset + ` OFFSET 0) AS effect
	 CROSS JOIN LATERAL (SELECT event.chain_transaction_id, event.status, event.finality, event.block_position
	         FROM chain_events AS event WHERE event.id = effect.event_id OFFSET 0) AS event
	 CROSS JOIN LATERAL (SELECT chain_tx.state, chain_tx.confirmed_at, chain_tx.reverted_at
	         FROM chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id OFFSET 0) AS chain_tx`
}

// AnyPosition is ConfirmedMoney's position for all the ledger has confirmed by now.
const AnyPosition = "9223372036854775807"

// ConfirmedMoney reads one row: confirmed, the asset's confirmed balance, by the ledger, at the customer address of
// alias wallet (deposit_wallet_id, wallet_id, address) up to the position, and late, whether it leaves a credit out. It
// sums the address's effects, a native asset's fees too, and the deposit gaps an operator credited. A credit the late
// pass has still to post is left out: its hold and its event come with its posting. The arguments are SQL expressions;
// spelled writes an address as the family compares it.
func ConfirmedMoney(wallet, asset, native, position string, spelled func(string) string) string {
	return `SELECT COALESCE(sum(effect.amount) FILTER (WHERE NOT effect.late), 0) + COALESCE((
	           SELECT sum(gap.delta) FROM deposit_gap_incidents AS gap
	            WHERE gap.deposit_wallet_id = ` + wallet + `.deposit_wallet_id AND gap.chain_asset_id = ` + asset + `
	              AND gap.status = 'credited' AND gap.position <= ` + position + `), 0) AS confirmed,
	       COALESCE(bool_or(effect.late), FALSE) AS late
	  FROM (SELECT effect.amount, effect.amount > 0
	           AND EXISTS (SELECT 1 FROM late_work_transactions AS late
	                        WHERE late.chain_transaction_id = event.chain_transaction_id OFFSET 0)
	           AND NOT EXISTS (SELECT 1 FROM ledger_postings AS posting
	                            WHERE posting.chain_effect_id = effect.id OFFSET 0) AS late
	          FROM ` + WalletEffects(wallet+".wallet_id", asset) + `
	         WHERE ` + spelled("effect.address") + ` = ` + spelled(wallet+".address") + `
	           AND (effect.kind = 'balance_delta' OR ` + native + ` AND effect.kind = 'fee')
	           AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
	           AND event.block_position <= ` + position + ` AND chain_tx.state = 'confirmed' OFFSET 0) AS effect`
}

// Coins the Bitcoin treasury's history still owes the UTXO set of alias cursor's network: the main wallet's walk is not
// completed (it completes with its last walk job), or the UTXO ingester has not replayed every page imported.
const BitcoinTreasuryHistoryOwed = `(cursor.replay_position < cursor.next_position OR EXISTS (
	SELECT 1 FROM wallet_meta AS treasury_meta
	 WHERE treasury_meta.blockchain_id = cursor.blockchain_id AND treasury_meta.history_sync_status <> 'completed'))`

// Bitcoin's deposits are coins, owed a consolidation while available at a deposit address, on a network whose lane
// opened a run. A run begun after one arrived that signed under the 200-input limit left it out on purpose (not
// worth its fee, history pending, a coinbase maturing); a full run did not. An address with a payment that waits for the
// shop owes nothing, and its coins age, and are left out on purpose, from its last release on. Last 7 days.
var BitcoinUnsweptDeposits = `
SELECT lane.blockchain_id::text AS network_id, lane.asset_id::text AS asset_id,
       extract(epoch FROM clock_timestamp() - min(GREATEST(owed.confirmed_at, freed.at))) AS seconds
  FROM (SELECT run.blockchain_id, native.id AS asset_id, max(run.created_at) FILTER (WHERE roomy.yes) AS room_at
          FROM bitcoin_sweep_runs AS run
          JOIN chain_assets AS native ON native.blockchain_id = run.blockchain_id AND native.standard = 'native'
         CROSS JOIN LATERAL (
             SELECT EXISTS (SELECT 1 FROM bitcoin_sweep_intents AS version
                             WHERE version.run_id = run.id AND version.input_count < 200) AS yes) AS roomy
         WHERE run.payment_hold_id IS NULL
         GROUP BY run.blockchain_id, native.id) AS lane
 -- One row an address, so its holds are read once and not per coin.
 CROSS JOIN LATERAL (
      SELECT coin.address, min(creator.confirmed_at) AS confirmed_at,
             min(creator.confirmed_at) FILTER (WHERE coin.created_at > lane.room_at) AS after_room
        FROM bitcoin_utxos AS coin
       -- Fenced, by key alone: a join on the network, or a state test the confirmed index answers, let stale statistics
       -- read every confirmed transaction once per coin.
       CROSS JOIN LATERAL (
            SELECT creator.confirmed_at, creator.state FROM chain_transactions AS creator
             WHERE creator.id = coin.chain_transaction_id
            OFFSET 0) AS creator
       WHERE coin.blockchain_id = lane.blockchain_id AND coin.status = 'available' AND creator.state = 'confirmed'
         AND coin.created_at > now() - interval '7 days'
       GROUP BY coin.address) AS coins
  JOIN deposit_wallets AS deposit ON deposit.address = coins.address AND deposit.blockchain_id = lane.blockchain_id
 CROSS JOIN LATERAL (
      -- One sent away held its address until its run ended, not until its answer.
      SELECT GREATEST(` + LastRelease("deposit.id") + `, (
                 SELECT max(sent.updated_at)
                   FROM (SELECT hold.id FROM payment_holds AS hold
                          WHERE hold.deposit_wallet_id = deposit.id AND hold.status = 'returned' OFFSET 0) AS hold
                  CROSS JOIN LATERAL (SELECT run.updated_at FROM bitcoin_sweep_runs AS run
                          WHERE run.payment_hold_id = hold.id AND run.status = 'confirmed' OFFSET 0) AS sent)) AS at) AS freed
 CROSS JOIN LATERAL (
      SELECT CASE WHEN lane.room_at IS NULL OR freed.at > lane.room_at THEN coins.confirmed_at
                  ELSE coins.after_room END AS confirmed_at) AS owed
 WHERE owed.confirmed_at IS NOT NULL
   AND NOT EXISTS (SELECT 1 FROM ` + OpenHolds("deposit.id") + `)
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

// Stores SentByOwnWallet's verdict on each asset the transactions filter picks (alias payment) credit to a wallet. The
// assets come as an array, which the planner counts as a few: a default estimate of hundreds read every wallet to hash
// them. The payment's events come from a CTE: on stale statistics the test's EXISTS read every event of the network.
func JudgeOwnSpends(filter string) string {
	return judgeOwnSpends("chain_transactions AS payment", filter)
}

// One ? (a uuid[]): JudgeOwnSpends of each pending payment among them, whose row the caller holds locked. A verdict
// stored before is judged again: a payment a reorg took may return with other transfers. Read by key from the array:
// beside the state, a key array walked every pending transaction.
var JudgePendingOwnSpends = judgeOwnSpends(`(SELECT DISTINCT wanted.id FROM unnest(?::uuid[]) AS wanted (id)) AS wanted
     CROSS JOIN LATERAL (
           SELECT payment.id, payment.blockchain_id, payment.state, payment.sender_address
             FROM chain_transactions AS payment WHERE payment.id = wanted.id
           OFFSET 0) AS payment`, `payment.state IN ('detected', 'confirming')`)

// Only an asset credited to a wallet is judged: customer_payments asks about no other, and each payout and sweep would
// leave its rows for good.
func judgeOwnSpends(payments, filter string) string {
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
                  SELECT effect.chain_asset_id, effect.wallet_id, effect.amount
                    FROM chain_effects AS effect WHERE effect.event_id = event.id
                  OFFSET 0) AS effect
            WHERE event.chain_transaction_id = payment.id
              AND effect.wallet_id IS NOT NULL AND effect.amount > 0)) AS moved (chain_asset_id)
     WHERE ` + filter + `
)
` + StoreOwnSpends("judged")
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
	 WHERE asset.standard = 'native' AND ` + filter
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

// Serializes a recovery's own doors (begin, accept, the startup guard: alone) with whoever asks whether one is open.
const RecoveryLock = `hashtextextended('fiatless:recovery', 0)`

// One ? for the network id: admissions hold it shared, and a scanner starts a step only if it can take it alone.
// Both sides must compute it identically, so it never changes.
const AdmissionLockKey = `hashtextextended('fiatless:asset_admission:' || ?::text, 0)`

// A network's name for people, the chain's then a test network's own ("Ethereum Sepolia"): listNetworks answers it and
// the start-over door has it typed back. network is the blockchains alias.
func NetworkName(network string) string {
	return `CASE WHEN ` + network + `.network IS NULL OR ` + network + `.network IN ('MAINNET', 'EVM') THEN ` + network +
		`.name ELSE ` + network + `.name || ' ' || initcap(` + network + `.network) END`
}

// OwnNonceLanded says whether the transaction that took the EVM nonce at alias allocation landed in a canonical block at
// or below position.
func OwnNonceLanded(position string) string {
	return `EXISTS (
		              SELECT 1
		                FROM signed_transaction_intents AS intent
		                JOIN chain_transactions AS landed
		                  ON landed.blockchain_id = allocation.blockchain_id AND landed.tx_hash = intent.tx_hash
		                JOIN chain_blocks AS block
		                  ON block.id = landed.inclusion_block_id AND block.blockchain_id = landed.blockchain_id
		                 AND block.status = 'canonical' AND block.position <= ` + position + `
		               -- Through withdrawal_id, which is indexed; evm_nonce_allocation_id is not.
		               WHERE intent.withdrawal_id = allocation.withdrawal_id
		                 AND intent.evm_nonce_allocation_id = allocation.id)`
}
