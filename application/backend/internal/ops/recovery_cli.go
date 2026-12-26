package ops

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func runRecoveryBegin(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("recovery-begin", flag.ContinueOnError)
	set.SetOutput(output)
	point := set.String("recovery-point", "", "the point restored to, RFC 3339")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "which restore, and why")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*point))
	if err != nil {
		return fmt.Errorf("-recovery-point must be an RFC 3339 time such as 2026-10-27T09:30:00Z: %w", err)
	}
	begun, err := BeginRecovery(ctx, db, BeginRecoveryRequest{RecoveryPoint: at, Operator: *operator, Reason: *reason})
	if err != nil {
		return err
	}
	fmt.Fprintf(output, `opened recovery %s, reaching back to %s
  audit event: %s
`, begun.Hold.ID, stamp(begun.Hold.RestoredThrough), begun.Hold.AuditEventID)
	if closed := begun.Superseded; closed != nil {
		fmt.Fprintf(output, `
Closed recovery %s, open since %s: the backup held it, or
recovery-begin ran twice. The new recovery reaches back to the earlier point of
the two. Transfers you matched or recorded stay decided. Enter again:
  - recovery-index-floor on every network that hands out deposit addresses, with
    the highest index handed out before this failure: the old number may be too low
The scanners' first %s and the payout lanes' checks start again by
themselves.
`, closed.ID, stamp(closed.OpenedAt), recoveryReadMargin)
	}
	fmt.Fprint(output, `
Payouts, sweeps and new deposit addresses wait until recovery-accept. Start the
api, let every scanner catch up, then follow recovery-status.
`)
	return nil
}

func runRecoveryMatchPayout(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("recovery-match-payout", flag.ContinueOnError)
	set.SetOutput(output)
	withdrawal := set.String("withdrawal", "", "the restored queued payout")
	txHash := set.String("tx", "", "the transfer that paid it")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "what you checked")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	id, err := uuid.Parse(*withdrawal)
	if err != nil {
		return fmt.Errorf("-withdrawal must be a withdrawal uuid: %w", err)
	}
	matched, err := MatchRecoveredPayout(ctx, db, MatchRecoveredPayoutRequest{
		WithdrawalID: id, TxHash: *txHash, Operator: *operator, Reason: *reason,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(output, `settled payout %s on transaction %s (chain %s)
  audit event: %s

The payout is confirmed with the principal and the fee the chain shows, and the
merchant receives its events again. No lane sends it.
`, matched.WithdrawalID, matched.TxHash, matched.BlockchainID, matched.AuditEventID)
	return nil
}

func runRecoveryRecordOutflow(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("recovery-record-outflow", flag.ContinueOnError)
	set.SetOutput(output)
	chain := set.String("network", "", "network id")
	txHash := set.String("tx", "", "the transfer")
	attested := set.Bool("pays-no-restored-payout", false,
		"you checked it paid none of the restored payouts it pays exactly")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "what it was")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	blockchainID, err := uuid.Parse(*chain)
	if err != nil {
		return fmt.Errorf("-network must be a network uuid: %w", err)
	}
	recorded, err := RecordRecoveredOutflow(ctx, db, RecordRecoveredOutflowRequest{
		BlockchainID: blockchainID, TxHash: *txHash, PaysNoRestoredPayout: *attested,
		Operator: *operator, Reason: *reason,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(output, `recorded transaction %s as a treasury incident (it moved %s)
  audit event: %s

The ledger counts it as the treasury's own movement once the recovery is
accepted, where the network's treasury is counted; acknowledge the incident on
the console.
`, recorded.TxHash, strings.Join(recorded.Moved, ", "), recorded.AuditEventID)
	return nil
}

func runRecoveryIndexFloor(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("recovery-index-floor", flag.ContinueOnError)
	set.SetOutput(output)
	chain := set.String("network", "", "network id")
	index := set.Int64("index", -1, "the highest index handed out before the failure")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "where the number comes from")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	blockchainID, err := uuid.Parse(*chain)
	if err != nil {
		return fmt.Errorf("-network must be a network uuid: %w", err)
	}
	floor, err := SetRecoveryIndexFloor(ctx, db, SetRecoveryIndexFloorRequest{
		BlockchainID: blockchainID, Index: *index, Operator: *operator, Reason: *reason,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(output, `the next deposit address on chain %s is handed out above index %d
  (the restored database had handed out up to %d)
  audit event: %s
`, floor.BlockchainID, floor.IndexFloor, floor.RestoredLastIndex, floor.AuditEventID)
	for _, network := range floor.Sharing {
		fmt.Fprintf(output, "  and on chain %s, which derives from the same seed and path\n", network)
	}
	return nil
}

func runRecoveryAccept(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("recovery-accept", flag.ContinueOnError)
	set.SetOutput(output)
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "what you checked")
	nonces := oldEVMNonces{}
	set.Var(nonces, "old-evm-nonce", "<network id>=<n>, once per EVM network with a treasury: the highest nonce "+
		"it used on the old instance or an explorer, or none")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	hold, auditID, err := AcceptRecovery(ctx, db, AcceptRecoveryRequest{
		Operator: *operator, Reason: *reason, OldEVMNonces: nonces})
	if err != nil {
		return err
	}
	fmt.Fprintf(output, `accepted recovery %s
  audit event: %s

Payouts, sweeps and deposit addresses resume on each lane's next tick. Tell your
merchants a recovery happened and from which time: they receive some events
again, and a payout they requested after the point is not in this database.
`, hold.ID, auditID)
	_, err = printPayoutSendHold(db.WithContext(ctx), output)
	return err
}

// -old-evm-nonce <network id>=<n|none>, repeated.
type oldEVMNonces map[uuid.UUID]*uint64

func (nonces oldEVMNonces) String() string { return "" }

func (nonces oldEVMNonces) Set(value string) error {
	network, stated, found := strings.Cut(value, "=")
	id, err := uuid.Parse(strings.TrimSpace(network))
	if !found || err != nil {
		return errors.New("write <network id>=<the highest nonce>, or <network id>=none")
	}
	if _, twice := nonces[id]; twice {
		return fmt.Errorf("network %s is stated twice", id)
	}
	if stated = strings.TrimSpace(stated); stated == "none" {
		nonces[id] = nil
		return nil
	}
	nonce, err := strconv.ParseUint(stated, 10, 64)
	if err != nil {
		return fmt.Errorf("network %s: the nonce must be a whole number, or none", id)
	}
	nonces[id] = &nonce
	return nil
}

// recovery-status: what the open recovery waits for, with the command for each step.
func PrintRecoveryStatus(ctx context.Context, db *gorm.DB, out io.Writer) error {
	if db == nil {
		return ErrInvalidRecovery
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		sendsHeld, err := printPayoutSendHold(tx, out)
		if err != nil {
			return err
		}
		hold, err := openHold(tx, "")
		if err != nil {
			return err
		}
		if hold == nil {
			var held bool
			if err := tx.Raw(`SELECT public.recovery_hold_open()`).Scan(&held).Error; err != nil {
				return fmt.Errorf("read the recovery hold: %w", err)
			}
			if held {
				fmt.Fprintln(out, "No recovery is open, but the database is not the cluster this deployment recorded "+
					"(a restore or a failover), so payouts, sweeps and new deposit addresses wait.\n"+
					"Restart the api to open a recovery, or run recovery-begin -recovery-point <the restore's point>.")
				return nil
			}
			if sendsHeld {
				fmt.Fprintln(out, "No recovery is open; sweeps and deposit addresses run.")
				return nil
			}
			fmt.Fprintln(out, "No recovery is open; payouts, sweeps and deposit addresses run.")
			return nil
		}
		fmt.Fprintf(out, "Recovery %s is open since %s (%s): %s\n  opened by %s; the restored database had read "+
			"through %s\nPayouts, sweeps and new deposit addresses wait until recovery-accept.\n",
			hold.ID, stamp(hold.OpenedAt), hold.Cause, hold.OpenReason, hold.OpenedBy, stamp(hold.RestoredThrough))
		if err := printOutflows(tx, *hold, out); err != nil {
			return err
		}
		if err := printDepositSpends(tx, *hold, out); err != nil {
			return err
		}
		if err := printRestoredPayouts(tx, out); err != nil {
			return err
		}
		if err := printIndexFloors(tx, *hold, out); err != nil {
			return err
		}
		blockers, err := recoveryBlockers(tx, *hold)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "\nBefore recovery-accept:")
		for _, blocker := range blockers {
			fmt.Fprintln(out, "  - "+blocker)
		}
		if err := printTreasuryHistoryWaits(tx, blockers, out); err != nil {
			return err
		}
		if err := printTreasuriesToLookAt(tx, out); err != nil {
			return err
		}
		if len(blockers) == 0 {
			fmt.Fprintln(out, `  nothing holds it: recovery-accept -operator <you> -reason "<what you checked>"`)
		}
		return nil
	})
}

// Holds nothing: a Bitcoin node that never showed the old database's send cannot be told from one that saw none.
func printTreasuriesToLookAt(tx *gorm.DB, out io.Writer) error {
	var treasuries []struct {
		Network string `gorm:"column:name"`
		Address string `gorm:"column:main_address"`
	}
	if err := tx.Raw(`
		SELECT blockchain.name, signer.main_address
		  FROM chain_signer_bindings AS signer
		  JOIN blockchains AS blockchain ON blockchain.id = signer.blockchain_id
		  JOIN chains AS family ON family.id = blockchain.chain_id AND family.is_active
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = signer.blockchain_id
		 WHERE runtime.namespace = ?
		 ORDER BY 1`, bitcoinNamespace).Scan(&treasuries).Error; err != nil {
		return fmt.Errorf("read the Bitcoin treasuries: %w", err)
	}
	for _, treasury := range treasuries {
		fmt.Fprintf(out, "  - on %s look at the treasury address %s on an explorer for an unconfirmed outgoing "+
			"transaction, and wait for one until it confirms: a node that crashed, was replaced or keeps no mempool "+
			"shows none\n", treasury.Network, treasury.Address)
	}
	return nil
}

// Why a Bitcoin network's mempool reading the accept waits for has not run: the treasury's history still owes coins.
func printTreasuryHistoryWaits(tx *gorm.DB, blockers []string, out io.Writer) error {
	var waits []struct {
		Name      string    `gorm:"column:name"`
		Namespace string    `gorm:"column:namespace"`
		Status    *string   `gorm:"column:history_sync_status"`
		Wallet    uuid.UUID `gorm:"column:wallet"`
		Replay    int64     `gorm:"column:replay_position"`
		Next      int64     `gorm:"column:next_position"`
	}
	if err := tx.Raw(`
		SELECT blockchain.name, runtime.namespace, meta.history_sync_status, meta.id AS wallet,
		       cursor.replay_position, cursor.next_position
		  FROM bitcoin_utxo_ingestion_cursors AS cursor
		  JOIN blockchains AS blockchain ON blockchain.id = cursor.blockchain_id
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = cursor.blockchain_id
		  LEFT JOIN wallet_meta AS meta ON meta.blockchain_id = cursor.blockchain_id
		 WHERE ` + sqlfrag.BitcoinTreasuryHistoryOwed + `
		 ORDER BY 1`).Scan(&waits).Error; err != nil {
		return fmt.Errorf("read the Bitcoin treasuries' history: %w", err)
	}
	for _, wait := range waits {
		reading, ok := pendingSendReadings[wait.Namespace]
		if !ok || !slices.Contains(blockers, fmt.Sprintf(reading, wait.Name)) {
			continue
		}
		state := fmt.Sprintf("its UTXO ingester replays blocks %d to %d", wait.Replay, wait.Next)
		if wait.Status != nil && *wait.Status == "failed" {
			state = "the walk failed: fix its cause (fiatless history names it), then history-resume -wallet " +
				wait.Wallet.String()
		} else if wait.Status != nil && *wait.Status != "completed" {
			state = "the walk is " + *wait.Status + " (fiatless history shows it)"
		}
		fmt.Fprintf(out, "  - on %s the treasury's history walk still owes coins, and one may be a coin the old "+
			"database spent, so that mempool reading waits: %s\n", wait.Name, state)
	}
	return nil
}

func stamp(at time.Time) string { return at.UTC().Format(time.RFC3339) }

func printOutflows(tx *gorm.DB, hold RecoveryHold, out io.Writer) error {
	var outflows []recoveryOutflow
	if err := tx.Raw(`SELECT * FROM (`+unknownOutflowsSQL+`) AS outflow
		 ORDER BY outflow.decision <> '', outflow.blockchain_id, outflow.inclusion_position, outflow.tx_hash`,
		hold.ID).Scan(&outflows).Error; err != nil {
		return fmt.Errorf("read the unknown transfers: %w", err)
	}
	fmt.Fprintln(out, "\nTreasury transfers the restored database did not know:")
	if len(outflows) == 0 {
		fmt.Fprintln(out, "  none read yet")
	}
	for _, outflow := range outflows {
		moved, err := treasuryLoss(tx, outflow.TransactionID)
		if err != nil {
			return err
		}
		block := "unconfirmed"
		if outflow.Position != nil {
			block = fmt.Sprintf("block %d", *outflow.Position)
		}
		recipient := outflow.Recipient
		if recipient == "" {
			if recipient, err = creditedOutsideTheTreasury(tx, outflow.TransactionID); err != nil {
				return err
			}
		}
		fmt.Fprintf(out, "  network %s  %s  %s %s  moved %s to %s\n", outflow.BlockchainID, outflow.TxHash,
			outflow.State, block, strings.Join(moved, ", "), recipient)
		switch {
		case outflow.Decision == "payout" && outflow.WithdrawalID != nil:
			fmt.Fprintf(out, "      decided by %s: paid restored payout %s\n", outflow.DecidedBy, *outflow.WithdrawalID)
			continue
		case outflow.Decision != "":
			fmt.Fprintf(out, "      decided by %s: recorded as a treasury incident\n", outflow.DecidedBy)
			continue
		case outflow.State != "confirmed":
			fmt.Fprintln(out, "      decide it once its network confirms it")
			continue
		}
		paid, err := payoutsPaidBy(tx, hold, outflow)
		if err != nil {
			return err
		}
		for _, payout := range paid {
			if payout.failedBeforeTheHold(hold) {
				fmt.Fprintf(out, "      pays payout %s exactly, which failed (%s at %s) before this recovery opened, "+
					"after the api start it reaches back to: %s; recovery-record-outflow -pays-no-restored-payout then "+
					"records it\n", payout.ID, payout.FailureCode, stamp(*payout.FailedAt), unsureFailure)
				continue
			}
			if payout.FailedAt != nil {
				fmt.Fprintf(out, "      pays payout %s exactly, which failed (%s at %s): if it paid it, the payout "+
					"was paid twice; keep the recovery open and call an engineer\n", payout.ID, payout.FailureCode,
					stamp(*payout.FailedAt))
				continue
			}
			fmt.Fprintf(out, "      pays restored payout %s exactly: recovery-match-payout -withdrawal %s -tx %s "+
				"-operator <you> -reason \"<what you checked>\"\n", payout.ID, payout.ID, outflow.TxHash)
		}
		attest := ""
		if len(paid) > 0 {
			attest = " -pays-no-restored-payout"
		}
		fmt.Fprintf(out, "      if it paid no restored payout: recovery-record-outflow -network %s -tx %s%s "+
			"-operator <you> -reason \"<what it was>\"\n", outflow.BlockchainID, outflow.TxHash, attest)
	}
	return nil
}

// The addresses the transfer credited outside the treasury, where the chain names no one recipient (Bitcoin's outputs).
func creditedOutsideTheTreasury(tx *gorm.DB, transactionID uuid.UUID) (string, error) {
	var credited []string
	if err := tx.Raw(`
		SELECT DISTINCT effect.address
		  FROM chain_transactions AS transaction
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = transaction.blockchain_id
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = transaction.blockchain_id
		  JOIN chain_events AS event
		    ON event.chain_transaction_id = transaction.id AND event.blockchain_id = transaction.blockchain_id
		  JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
		 WHERE transaction.id = ? AND event.status <> 'orphaned' AND effect.amount > 0 AND NOT (`+effectAtTreasury+`)
		 ORDER BY 1`, transactionID).Scan(&credited).Error; err != nil {
		return "", fmt.Errorf("read whom the transfer paid: %w", err)
	}
	if len(credited) > 5 {
		return strings.Join(credited[:5], ", ") + fmt.Sprintf(" and %d more", len(credited)-5), nil
	}
	if len(credited) == 0 {
		return "no address outside the treasury", nil
	}
	return strings.Join(credited, ", "), nil
}

// Information only: a confirmed spend from a deposit address that no sweep here names, such as a sweep or consolidation
// the old instance sent after the point. The treasury lost nothing, so it decides nothing.
func printDepositSpends(tx *gorm.DB, hold RecoveryHold, out io.Writer) error {
	var spends []struct {
		Network string `gorm:"column:network"`
		TxHash  string `gorm:"column:tx_hash"`
	}
	if err := tx.Raw(`
		SELECT blockchain.name AS network, transaction.tx_hash
		  FROM recovery_holds AS hold
		  JOIN chain_transactions AS transaction
		    ON transaction.created_at > hold.restored_through - interval '5 minutes'
		  JOIN blockchains AS blockchain ON blockchain.id = transaction.blockchain_id
		 WHERE hold.id = ? AND transaction.state = 'confirmed'
		   AND EXISTS (
		       SELECT 1
		         FROM `+effectsByTheirKeys+`
		         JOIN deposit_wallets AS deposit
		           ON lower(deposit.address) = lower(effect.address) AND deposit.blockchain_id = effect.blockchain_id
		        WHERE event.blockchain_id = transaction.blockchain_id AND effect.blockchain_id = event.blockchain_id
		          AND event.status = 'canonical' AND effect.amount < 0)
		   AND NOT EXISTS (SELECT 1 FROM signed_transaction_intents AS intent
		                    WHERE intent.blockchain_id = transaction.blockchain_id AND intent.tx_hash = transaction.tx_hash)
		   AND NOT EXISTS (SELECT 1 FROM bitcoin_sweep_intents AS intent
		                    WHERE intent.blockchain_id = transaction.blockchain_id AND intent.txid = transaction.tx_hash)
		   AND NOT EXISTS (SELECT 1 FROM bitcoin_sweep_transaction_links AS link
		                    WHERE link.chain_transaction_id = transaction.id)
		 ORDER BY blockchain.name, transaction.inclusion_position, transaction.tx_hash`, hold.ID).
		Scan(&spends).Error; err != nil {
		return fmt.Errorf("read the deposit addresses' unknown spends: %w", err)
	}
	if len(spends) == 0 {
		return nil
	}
	fmt.Fprintln(out, "\nDeposit addresses spent by a transaction no sweep here names, such as one the old instance "+
		"sent after the point (information: once the recovery is accepted the treasury's credit posts where the "+
		"network's treasury is counted; elsewhere Count the treasury):")
	for _, spend := range spends {
		fmt.Fprintf(out, "  %s  %s\n", spend.Network, spend.TxHash)
	}
	return nil
}

// Paid once the recovery is accepted, unless a transfer matched them or every attempt is spent.
func printRestoredPayouts(tx *gorm.DB, out io.Writer) error {
	var payouts []struct {
		ID          uuid.UUID `gorm:"column:id"`
		Network     string    `gorm:"column:network"`
		Status      string    `gorm:"column:status"`
		Amount      string    `gorm:"column:amount"`
		Destination string    `gorm:"column:destination_address"`
		Spent       bool      `gorm:"column:spent"`
	}
	if err := tx.Raw(`
		SELECT withdrawal.id, blockchain.name AS network, withdrawal.status,
		       trim_scale(withdrawal.amount)::text || ' ' || coin.code AS amount, withdrawal.destination_address,
		       withdrawal.attempt_count >= withdrawal.max_attempts AS spent
		  FROM withdrawals AS withdrawal
		  JOIN blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
		  JOIN chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE withdrawal.status IN ('queued', 'signing')
		 ORDER BY blockchain.name, withdrawal.created_at, withdrawal.id`).Scan(&payouts).Error; err != nil {
		return fmt.Errorf("read the restored payouts: %w", err)
	}
	fmt.Fprintln(out, "\nPayouts not yet sent here (paid after recovery-accept unless matched; check each against "+
		"the old database or your merchants):")
	if len(payouts) == 0 {
		fmt.Fprintln(out, "  none")
	}
	for _, payout := range payouts {
		spent := ""
		if payout.Spent {
			spent = "  (every attempt spent: never claimed again)"
		}
		fmt.Fprintf(out, "  %s  %s  %s  %s to %s%s\n", payout.Network, payout.ID, payout.Status, payout.Amount,
			payout.Destination, spent)
	}
	return nil
}

func printIndexFloors(tx *gorm.DB, hold RecoveryHold, out io.Writer) error {
	var networks []struct {
		ID       uuid.UUID `gorm:"column:blockchain_id"`
		Name     string    `gorm:"column:name"`
		Issued   int64     `gorm:"column:issued"`
		Restored *int64    `gorm:"column:restored_last_index"`
		Floor    *int64    `gorm:"column:index_floor"`
		SetBy    string    `gorm:"column:set_by"`
	}
	// The counter its seed and path share: what any network on them handed out.
	if err := tx.Raw(`
		SELECT meta.blockchain_id, blockchain.name, `+repositories.SharedLastIndex("meta.blockchain_id")+` AS issued,
		       floor.restored_last_index, floor.index_floor, COALESCE(audit.actor_id, '') AS set_by
		  FROM wallet_meta AS meta
		  JOIN blockchains AS blockchain ON blockchain.id = meta.blockchain_id
		  LEFT JOIN recovery_index_floors AS floor
		    ON floor.hold_id = ? AND floor.blockchain_id = meta.blockchain_id
		  LEFT JOIN audit_events AS audit ON audit.id = floor.audit_event_id
		 ORDER BY blockchain.name`, hold.ID).Scan(&networks).Error; err != nil {
		return fmt.Errorf("read the deposit indexes: %w", err)
	}
	fmt.Fprintln(out, "\nDeposit address indexes (the next address is handed out above the floor):")
	if len(networks) == 0 {
		fmt.Fprintln(out, "  no network hands out deposit addresses")
	}
	for _, network := range networks {
		if network.Floor != nil && network.Restored != nil {
			fmt.Fprintf(out, "  %s: floor %d set by %s (the restored database had handed out up to %d)\n",
				network.Name, *network.Floor, network.SetBy, *network.Restored)
			continue
		}
		fmt.Fprintf(out, "  %s: handed out up to %d here, no floor yet: recovery-index-floor -network %s -index "+
			"<the highest index handed out before the failure> -operator <you> -reason \"<where that number "+
			"comes from>\"\n", network.Name, network.Issued, network.ID)
	}
	return nil
}
