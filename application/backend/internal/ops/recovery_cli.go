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

	"github.com/devforth/fiatless/application/backend/internal/dbclock"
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
the two. The scanners' first %s and the payout lanes' checks start again
by themselves.
`, closed.ID, stamp(closed.OpenedAt), recoveryReadMargin)
	}
	if len(begun.Forgotten) > 0 {
		fmt.Fprintf(output, `
The closed recovery waited for these transactions of the old database, and this
one does not. Look each up on an explorer: while one is unconfirmed there, do
not run recovery-accept.
  %s
`, strings.Join(begun.Forgotten, "\n  "))
	}
	fmt.Fprint(output, `
Payouts, sweeps and new deposit addresses wait until recovery-accept. Start the
api, let every scanner catch up, then follow recovery-status.
`)
	return nil
}

func runRecoveryAccept(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("recovery-accept", flag.ContinueOnError)
	set.SetOutput(output)
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "what you checked")
	nonces := oldEVMNonces{}
	set.Var(nonces, "old-evm-nonce", "<network id>=<n>, once per EVM network with a treasury: the highest nonce of a "+
		"transaction the old instance sent, or none")
	var paidFailed []uuid.UUID
	set.Func("paid-failed-payout", "a payout marked failed that a transfer paid, whose merchant you tell",
		func(value string) error {
			id, err := uuid.Parse(value)
			paidFailed = append(paidFailed, id)
			return err
		})
	if err := parseFlags(set, args); err != nil {
		return err
	}
	accepted, err := AcceptRecovery(ctx, db, AcceptRecoveryRequest{
		Operator: *operator, Reason: *reason, OldEVMNonces: nonces, PaidFailedPayouts: paidFailed})
	if err != nil {
		return err
	}
	fmt.Fprintf(output, `accepted recovery %s
  audit event: %s
  %d unknown transfer(s) recorded as treasury outflows
  %d payout(s) sent to approval
`, accepted.Hold.ID, accepted.AuditEventID, len(accepted.Plan.Outflows), len(accepted.Plan.Payouts))
	if asked := len(accepted.Plan.HeldPayments); asked > 0 {
		fmt.Fprintf(output, "  %d held payment(s) wait for their shop's answer again\n", asked)
	}
	for _, network := range accepted.Raised {
		fmt.Fprintf(output, "  %s: the next deposit address is handed out above index %d (it was %d)\n", network.Name,
			network.To, network.From)
	}
	for _, payout := range accepted.Plan.PaidFailed {
		fmt.Fprintf(output, "  tell its merchant: %s\n", payout)
	}
	fmt.Fprintln(output)
	sendsHeld, err := printPayoutSendHold(db.WithContext(ctx), output)
	resumed := "Payouts, sweeps and deposit addresses resume on each lane's next tick."
	if sendsHeld {
		resumed = "Deposit addresses are handed out again."
	}
	fmt.Fprintln(output, resumed+`
Tell your merchants a recovery happened and from which time: they receive some
events again, and a payout they requested after the point is not in this
database. Ask about every payout that waits for approval: one already reported
paid is ended with "This transaction paid it", one reported failed is rejected,
never approved.`)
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
				fmt.Fprintln(out, "No recovery is open; deposit addresses run.")
				return nil
			}
			fmt.Fprintln(out, "No recovery is open; payouts, sweeps and deposit addresses run.")
			return nil
		}
		fmt.Fprintf(out, "Recovery %s is open since %s (%s): %s\n  if this database was restored after that time, run "+
			"recovery-begin\n  opened by %s; the restored database had read through %s\nPayouts, sweeps and new deposit "+
			"addresses wait until recovery-accept.\n",
			hold.ID, stamp(hold.OpenedAt), hold.Cause, hold.OpenReason, hold.OpenedBy, stamp(hold.RestoredThrough))
		plan, err := planRecovery(tx, *hold)
		if err != nil {
			return err
		}
		if err := printOutflows(tx, plan.Outflows, out); err != nil {
			return err
		}
		if err := printDepositSpends(tx, *hold, out); err != nil {
			return err
		}
		fmt.Fprintln(out, "\nPayouts recovery-accept sends to approval:")
		if len(plan.Payouts) == 0 {
			fmt.Fprintln(out, "  none")
		}
		for _, payout := range plan.Payouts {
			fmt.Fprintf(out, "  %s  %s  %s  %s to %s\n", payout.Network, payout.ID, payout.Status, payout.Amount,
				payout.Destination)
		}
		if len(plan.HeldPayments) > 0 {
			fmt.Fprintln(out, "\nHeld payments on their way to a shop's address, whose shop recovery-accept asks again:")
		}
		for _, held := range plan.HeldPayments {
			fmt.Fprintf(out, "  %s  %s  %s to %s\n", held.Network, held.ID, held.Amount, held.Destination)
		}
		if err := printRestoredIndexes(tx, out); err != nil {
			return err
		}
		fmt.Fprintln(out, "\nBefore recovery-accept:")
		for _, wait := range plan.Waits {
			fmt.Fprintln(out, "  - "+wait)
		}
		for _, payout := range plan.PaidFailed {
			fmt.Fprintf(out, "  - %s: tell its merchant, then add -paid-failed-payout %s to recovery-accept\n", payout,
				payout.ID)
		}
		if err := printTreasuryHistoryWaits(tx, plan.Waits, out); err != nil {
			return err
		}
		if err := printTreasuriesToLookAt(tx, out); err != nil {
			return err
		}
		if len(plan.Waits) > 0 {
			return nil
		}
		return printAcceptCommand(tx, plan.PaidFailed, out)
	})
}

// The command that passes: each statement the accept refuses without (checkOldEVMNonces, paidFailedPayouts) is in it.
func printAcceptCommand(tx *gorm.DB, paidFailed []paidFailedPayout, out io.Writer) error {
	var treasuries []struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		Network      string    `gorm:"column:name"`
	}
	if err := tx.Raw(`
		SELECT signer.blockchain_id, blockchain.name
		  FROM chain_signer_bindings AS signer
		  JOIN blockchains AS blockchain ON blockchain.id = signer.blockchain_id
		  JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = signer.blockchain_id
		 WHERE runtime.namespace = ?
		 ORDER BY blockchain.name, signer.blockchain_id`, evmNamespace).Scan(&treasuries).Error; err != nil {
		return fmt.Errorf("read the EVM treasuries: %w", err)
	}
	said := "nothing holds it"
	if len(paidFailed) > 0 {
		said = "once each merchant is told"
	}
	fmt.Fprintf(out, `  %s: recovery-accept -operator <you> -reason "<what you checked>"`, said)
	for _, treasury := range treasuries {
		fmt.Fprintf(out, " -old-evm-nonce %s=<highest nonce sent on %s, or none>", treasury.BlockchainID, treasury.Network)
	}
	for _, payout := range paidFailed {
		fmt.Fprintf(out, " -paid-failed-payout %s", payout.ID)
	}
	fmt.Fprintln(out)
	return nil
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
		fmt.Fprintf(out, "  - on %s look at the treasury address %s on an explorer for an outgoing transaction that is "+
			"unconfirmed, or that the list above does not show, and wait until the list shows it confirmed: a node "+
			"that crashed, was replaced or keeps no mempool shows none\n", treasury.Network, treasury.Address)
	}
	return nil
}

// Why a Bitcoin network's mempool reading the accept waits for has not run: the treasury's history still owes coins.
func printTreasuryHistoryWaits(tx *gorm.DB, blockers []string, out io.Writer) error {
	var waits []struct {
		Name      string  `gorm:"column:name"`
		Namespace string  `gorm:"column:namespace"`
		Status    *string `gorm:"column:history_sync_status"`
		Replay    int64   `gorm:"column:replay_position"`
		Next      int64   `gorm:"column:next_position"`
	}
	if err := tx.Raw(`
		SELECT blockchain.name, runtime.namespace, meta.history_sync_status,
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
			state = "the walk failed: the network's page in the console says why; fix that, then press Retry there"
		} else if wait.Status != nil && *wait.Status != "completed" {
			state = "the walk is " + *wait.Status + " (the network's page in the console shows it)"
		}
		fmt.Fprintf(out, "  - on %s the treasury's history walk still owes coins, and one may be a coin the old "+
			"database spent, so that mempool reading waits: %s\n", wait.Name, state)
	}
	return nil
}

func stamp(at time.Time) string { return at.UTC().Format(time.RFC3339) }

func printOutflows(tx *gorm.DB, outflows []recoveryOutflow, out io.Writer) error {
	fmt.Fprintln(out, "\nTreasury transfers the restored database did not know (recovery-accept records each as an "+
		"outflow, which holds an equal payout):")
	if len(outflows) == 0 {
		fmt.Fprintln(out, "  none read yet")
	}
	for _, outflow := range outflows {
		block := "unconfirmed"
		if outflow.Position != nil {
			block = fmt.Sprintf("block %d", *outflow.Position)
		}
		recipient := outflow.Recipient
		if recipient == "" {
			var err error
			if recipient, err = creditedOutsideTheTreasury(tx, outflow.TransactionID); err != nil {
				return err
			}
		}
		fmt.Fprintf(out, "  %s  %s  %s %s  moved %s to %s\n", outflow.Network, outflow.TxHash, outflow.State, block,
			strings.Join(outflow.Moved, ", "), recipient)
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

func printRestoredIndexes(tx *gorm.DB, out io.Writer) error {
	now, err := dbclock.Wall(tx)
	if err != nil {
		return err
	}
	var networks []struct {
		ID     uuid.UUID `gorm:"column:blockchain_id"`
		Name   string    `gorm:"column:name"`
		Issued int64     `gorm:"column:issued"`
	}
	// The counter its seed and path share: what any network on them handed out. The log and the command name the id.
	if err := tx.Raw(`
		SELECT meta.blockchain_id, blockchain.name || ' ' || blockchain.network AS name, ` + repositories.SharedLastIndex("meta.blockchain_id") + ` AS issued
		  FROM wallet_meta AS meta
		  JOIN blockchains AS blockchain ON blockchain.id = meta.blockchain_id
		 ORDER BY blockchain.name, meta.blockchain_id`).Scan(&networks).Error; err != nil {
		return fmt.Errorf("read the deposit indexes: %w", err)
	}
	fmt.Fprintf(out, "\nDeposit addresses after recovery-accept (the database's clock reads %s):\n", stamp(now))
	if len(networks) == 0 {
		fmt.Fprintln(out, "  no network hands out deposit addresses")
		return nil
	}
	for _, network := range networks {
		fmt.Fprintf(out, "  %s (%s): handed out above index %d (up to %d here)\n", network.Name, network.ID,
			restoredIndex(network.Issued, now), network.Issued)
	}
	fmt.Fprintln(out, "  If a \"deposit address issued\" line since the backup, in any instance's log, shows a higher "+
		"index, raise it to that one first: in the console, open the network, then Details.")
	return nil
}
