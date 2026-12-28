package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A credit that waits, or waited, for the shop's answer, as held_payment() writes it.
type HeldPaymentRecord struct {
	ID          uuid.UUID               `json:"id"`
	Status      string                  `json:"status"`
	Destination *HeldPaymentDestination `json:"destination"`
	AmountSent  *string                 `json:"amount_sent"`
	TxHash      *string                 `json:"tx_hash"`
	Reason      *string                 `json:"reason"`
}

type HeldPaymentDestination struct {
	Address string `json:"address"`
	Tag     *int64 `json:"tag"`
}

const (
	heldPaymentWaiting       = "waiting"
	heldPaymentNeedsApproval = "needs_approval"
	heldPaymentSending       = "sending"
	heldPaymentReleased      = "released"
	heldPaymentReturned      = "returned"
)

var (
	errHeldPaymentNotConfirmed = &ConflictError{Code: "payment_not_confirmed",
		Message: "a chain reorganisation took the payment: credit nothing, and answer once transaction.confirmed names it again"}
	errHeldPaymentAnswered = &ConflictError{Code: "resource_conflict",
		Message: "another answer stands: getTransaction shows it, and the money moves by it"}
	// ErrOwnDestination refuses to send a held payment to an address of the install.
	ErrOwnDestination = errors.New("the destination is an address of this install")
)

type heldPaymentRow struct {
	Status        string             `gorm:"column:status"`
	Address       *string            `gorm:"column:destination_address"`
	Tag           *int64             `gorm:"column:destination_tag"`
	AssetID       uuid.UUID          `gorm:"column:chain_asset_id"`
	Amount        ledger.ExactAmount `gorm:"column:amount"`
	PaymentStands bool               `gorm:"column:payment_stands"`
}

// AnswerHeldPayment takes the shop's answer for a payment that waits: without an address it is released and swept as any
// other; with one it goes there straight from the customer's address, within the payout limits or once a person approves.
// The same answer again changes nothing. person names who answers in the shop's place, past the limits; nil is the shop.
func (s *SQLExternalAPIStore) AnswerHeldPayment(
	ctx context.Context, id uuid.UUID, to *HeldPaymentDestination, keyID string, person func(*gorm.DB) (string, error),
) (HeldPaymentRecord, error) {
	var answered HeldPaymentRecord
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Shared with the doors of a recovery: the restored database may not show an answer the lost one took.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock_shared(` + sqlfrag.RecoveryLock + `)`).Error; err != nil {
			return fmt.Errorf("serialize with the recovery: %w", err)
		}
		var recovering bool
		if err := tx.Raw(`SELECT public.recovery_hold_open()`).Row().Scan(&recovering); err != nil {
			return fmt.Errorf("read the recovery: %w", err)
		}
		if recovering {
			return fmt.Errorf("%w: a recovery is open", ErrServiceUnavailable)
		}
		// A second answer waits here for the first, then reads what it left.
		var held heldPaymentRow
		found := tx.Raw(`
			SELECT hold.status, hold.destination_address, hold.destination_tag, hold.chain_asset_id, hold.amount,
			       payment.state = 'confirmed' AS payment_stands
			  FROM payment_holds AS hold JOIN chain_transactions AS payment ON payment.id = hold.chain_transaction_id
			 WHERE hold.id = ? FOR UPDATE OF hold`, id).Scan(&held)
		if found.Error != nil {
			return fmt.Errorf("lock the hold: %w", found.Error)
		}
		if found.RowsAffected == 0 {
			return ErrExternalAPINotFound
		}
		if err := s.answerHeldPayment(ctx, tx, id, held, to, keyID, person); err != nil {
			return err
		}
		var object []byte
		if err := tx.Raw(`SELECT public.held_payment(?)`, id).Row().Scan(&object); err != nil {
			return fmt.Errorf("read the held payment: %w", err)
		}
		return json.Unmarshal(object, &answered)
	})
	if err != nil {
		return HeldPaymentRecord{}, fmt.Errorf("answer for a held payment: %w", err)
	}
	return answered, nil
}

func (s *SQLExternalAPIStore) answerHeldPayment(
	ctx context.Context, tx *gorm.DB, id uuid.UUID, held heldPaymentRow, to *HeldPaymentDestination, keyID string,
	person func(*gorm.DB) (string, error),
) error {
	open := held.Status == heldPaymentWaiting || held.Status == heldPaymentNeedsApproval
	next := map[string]any{"status": heldPaymentReleased, "address": nil, "tag": nil, "usd": nil, "person": nil, "reason": nil}
	action := "held_payment.release"
	if to == nil {
		if held.Status == heldPaymentReleased {
			return nil
		}
	} else {
		destination, err := canonicalHeldDestination(tx, held.AssetID, *to)
		if err != nil {
			return err
		}
		sent := held.Status == heldPaymentSending || held.Status == heldPaymentReturned
		if sent && *held.Address == destination.Address && equalPointers(held.Tag, destination.Tag) {
			return nil
		}
		to, action = &destination, "held_payment.send"
	}
	switch {
	case !open:
		return errHeldPaymentAnswered
	case !held.PaymentStands:
		return errHeldPaymentNotConfirmed
	}
	who := ""
	if person != nil {
		var err error
		if who, err = person(tx); err != nil {
			return err
		}
	}
	if to != nil {
		approval, err := s.approveHeldPayment(ctx, tx, held, *to, who)
		if err != nil {
			return err
		}
		next["status"], next["address"], next["tag"] = heldPaymentSending, to.Address, to.Tag
		next["usd"], next["reason"] = approval.usdValue, approval.reason
		if approval.status == models.WithdrawalStatusNeedsApproval {
			next["status"] = heldPaymentNeedsApproval
		}
		if who != "" {
			next["person"] = who
		}
	}
	// The database's own time, after the lock: a send that failed before this answer is older than it. The same answer to
	// a payment that waits for a person moves nothing.
	next["id"], next["was"] = id, held.Status
	reason := "@reason"
	if to == nil {
		// Said on the release too, whatever the shop tried between: it credits only one whose money was still there.
		reason = `CASE WHEN reason = '` + outbound.ReasonMoneyLeft + `' OR ` + sqlfrag.MoneyLeft("hold") + `
		                     THEN '` + outbound.ReasonMoneyLeft + `' WHEN restored THEN '` + outbound.ReasonRestored + `' END`
	}
	changed := tx.Exec(`
		UPDATE payment_holds AS hold
		   SET status = @status, destination_address = @address, destination_tag = @tag, usd_value = @usd,
		       new_destination = FALSE, approved_by = @person, reason = `+reason+`, answered_at = clock_timestamp()
		 WHERE id = @id AND status = @was
		   AND (status, destination_address, destination_tag) IS DISTINCT FROM (@status, @address, @tag)`, next)
	if changed.Error != nil {
		return fmt.Errorf("write the answer: %w", changed.Error)
	}
	if changed.RowsAffected == 0 || person != nil {
		return nil
	}
	return RecordOperatorAudit(tx, "operator:"+keyID, action, "held_payment", id.String(),
		map[string]any{"status": held.Status, "destination": held.Address, "tag": held.Tag},
		map[string]any{"status": next["status"], "destination": next["address"], "tag": next["tag"]})
}

// The address as the install writes it; one the network cannot pay is refused as a payout to it is.
func canonicalHeldDestination(tx *gorm.DB, assetID uuid.UUID, to HeldPaymentDestination) (HeldPaymentDestination, error) {
	descriptor, err := withdrawalDestinationDescriptor(tx, assetID)
	if err != nil {
		return HeldPaymentDestination{}, err
	}
	validated, err := validateWithdrawalDestination(withdrawalAsset{ChainCode: descriptor.ChainCode,
		Network: descriptor.Network, Standard: descriptor.AssetStandard},
		CreateWithdrawalParams{DestinationAddress: to.Address, DestinationTag: to.Tag})
	if err != nil {
		return HeldPaymentDestination{}, err
	}
	return HeldPaymentDestination{Address: validated.CanonicalAddress, Tag: validated.Tag}, nil
}

// How the install starts the send: as a payout of the same amount to the same address, or at once with a person.
func (s *SQLExternalAPIStore) approveHeldPayment(
	ctx context.Context, tx *gorm.DB, held heldPaymentRow, to HeldPaymentDestination, person string,
) (payoutApproval, error) {
	asset, err := loadWithdrawalAsset(tx, held.AssetID, s.enabledNetworkIDs, s.runtimeAssetCapabilities)
	if errors.Is(err, unknownPayoutAsset) {
		// This request names no asset.
		err = ErrAssetUnavailable
	}
	if err != nil {
		return payoutApproval{}, err
	}
	column := func(name string) string { return name + ` = @address` }
	if chainFamily(asset.ChainCode) == evmFamily {
		column = func(name string) string { return `lower(` + name + `) = lower(@address)` }
	}
	var ours bool
	if err := tx.Raw(`
		SELECT EXISTS (SELECT 1 FROM chain_signer_bindings WHERE `+column("main_address")+`)
		    OR EXISTS (SELECT 1 FROM deposit_wallets WHERE `+column("address")+`)`,
		map[string]any{"address": to.Address}).Row().Scan(&ours); err != nil {
		return payoutApproval{}, fmt.Errorf("look for the address among the install's own: %w", err)
	}
	if ours {
		return payoutApproval{}, ErrOwnDestination
	}
	token := networkToken{asset.NetworkID, asset.AssetKey}
	if person != "" {
		// No limit counts it; the alerts on what people approve do.
		_, usd, err := payoutUSDValue(ctx, tx, s.usdPrice, asset.AssetCode, token, held.Amount)
		return payoutApproval{status: models.WithdrawalStatusQueued, usdValue: usd}, err
	}
	return decidePayoutApproval(ctx, tx, s.usdPrice, asset.AssetCode, token, to.Address, to.Tag, held.Amount)
}
