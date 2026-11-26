package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/treasurycustody"
)

// How many of the new address's last characters the person types back.
const RebindSuffixLength = 6

// Why the re-bind door refused.
const (
	RebindNotHalted           = "network_not_halted"
	RebindTypedSuffixMismatch = "typed_suffix_mismatch"
	RebindPendingRestart      = "rebind_pending_restart"
	RebindCustomerAddresses   = "customer_addresses_issued"
	RebindLedgerCountsMoney   = "ledger_counts_money"
	RebindPayoutInFlight      = "payout_in_flight"
	RebindHistoryRunning      = "history_walk_running"
)

const (
	rebindConsoleAction = "admin_console.treasury.rebind"
	rebindAuditAction   = "chain_signer_binding.rebind"
)

// The door function's refusals, by the stable name each carries, and what the person reads.
var rebindRefusals = map[string]RebindRefusal{
	"rebind_changes_nothing": {Code: RebindPendingRestart, Message: "the treasury is already bound to the address " +
		"this seed derives; restart the api to resume the network"},
	"rebind_refused_customer_addresses": {Code: RebindCustomerAddresses, Message: "the bound seed issued customer " +
		"addresses on this network, and this seed could never sweep them; restore the seed that derives the bound " +
		"treasury"},
	"rebind_refused_ledger_counts_money": {Code: RebindLedgerCountsMoney, Message: "the ledger counts money on this " +
		"network, which sits at the bound treasury; restore the seed that derives it"},
	"rebind_refused_payout_in_flight": {Code: RebindPayoutInFlight, Message: "a payout on this network is not " +
		"finished; restore the seed that derives the bound treasury until it is"},
	"rebind_refused_history_running": {Code: RebindHistoryRunning, Message: "the bound treasury's history is still " +
		"being read; try again in a few minutes"},
}

type RebindRefusal struct {
	Code    string
	Message string
}

func (r *RebindRefusal) Error() string { return r.Code + ": " + r.Message }

var (
	ErrInvalidRebind  = errors.New("invalid treasury re-bind")
	ErrRebindNotFound = errors.New("no such network")
)

type RebindRequest struct {
	NetworkID   uuid.UUID
	TypedSuffix string
	Reason      string
	// The audit row the console wrote before calling; it names the person.
	ConsoleAuditEventID uuid.UUID
	// The API key that called.
	Operator string
}

// What the old treasury was last read to hold: it stays there, outside the ledger.
type LeftBehind struct {
	ChainAssetID uuid.UUID `json:"chain_asset_id"`
	Amount       string    `json:"amount"`
	Position     int64     `json:"position"`
	ReadAt       time.Time `json:"read_at"`
}

type ReboundTreasury struct {
	NetworkID           uuid.UUID    `json:"network_id"`
	Revision            int          `json:"revision"`
	PreviousAddress     string       `json:"previous_address"`
	Address             string       `json:"address"`
	Status              string       `json:"status"`
	LeftBehind          []LeftBehind `json:"left_behind"`
	AuditEventID        uuid.UUID    `json:"audit_event_id"`
	ConsoleAuditEventID uuid.UUID    `json:"console_audit_event_id"`
	ReboundBy           string       `json:"rebound_by"`
}

// The last characters of an address, as the person reads them off the banner.
func RebindSuffix(address string) string {
	runes := []rune(strings.TrimSpace(address))
	return string(runes[max(0, len(runes)-RebindSuffixLength):])
}

// Binds a halted network to the treasury this process's seed derives, through the door function, which refuses while
// the network holds anything the old seed would strand. halt is this process's, nil when the network is not halted.
func RebindTreasury(
	ctx context.Context, db *gorm.DB, request RebindRequest, halt *provisioning.TreasuryHalt,
) (ReboundTreasury, error) {
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if db == nil || request.NetworkID == uuid.Nil || request.ConsoleAuditEventID == uuid.Nil {
		return ReboundTreasury{}, fmt.Errorf("%w: a network and the console's audit event are required",
			ErrInvalidRebind)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return ReboundTreasury{}, fmt.Errorf("%w: %s", ErrInvalidRebind, refusal)
	}
	typed := strings.TrimSpace(request.TypedSuffix)
	var rebound ReboundTreasury
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// A Count or the treasury branch beside this waits, or this waits for it.
		if err := treasurycustody.LockExclusive(tx, request.NetworkID); err != nil {
			return err
		}
		var known bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM blockchains WHERE id = ?)`, request.NetworkID).
			Row().Scan(&known); err != nil {
			return fmt.Errorf("read the network: %w", err)
		}
		if !known {
			return ErrRebindNotFound
		}
		person, err := rebindConsoleActor(tx, request.NetworkID, request.ConsoleAuditEventID, typed, reason)
		if err != nil {
			return err
		}
		if halt == nil || halt.BlockchainID != request.NetworkID {
			return &RebindRefusal{Code: RebindNotHalted, Message: "this seed derives the bound treasury; nothing " +
				"to re-bind"}
		}
		derived := halt.Configured
		if typed != RebindSuffix(derived.MainAddress) {
			return &RebindRefusal{Code: RebindTypedSuffixMismatch, Message: fmt.Sprintf(
				"type the last %d characters of the new address exactly as shown", RebindSuffixLength)}
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: person, Action: rebindAuditAction, TargetType: "blockchain", TargetID: request.NetworkID.String(),
			Before: map[string]any{"main_address": halt.Bound},
			After: map[string]any{
				"signer_profile": derived.Profile, "derivation_scheme": derived.DerivationScheme,
				"coin_type": derived.CoinType, "main_address": derived.MainAddress,
				"main_derivation_path": derived.MainDerivationPath,
			},
			Metadata: map[string]any{
				"reason": reason, "console_audit_event_id": request.ConsoleAuditEventID.String(), "api_key": operator,
			},
		})
		if err != nil {
			return err
		}
		if err := tx.Raw(`SELECT public.rebind_chain_signer_binding(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			request.NetworkID, derived.Profile, derived.DerivationScheme, int64(derived.CoinType), derived.MainAddress,
			derived.MainDerivationPath, person, reason, auditID).Row().Scan(&rebound.Revision); err != nil {
			var refused *pgconn.PgError
			if errors.As(err, &refused) {
				if refusal, ok := rebindRefusals[refused.ConstraintName]; ok {
					return &refusal
				}
			}
			return fmt.Errorf("re-bind the treasury: %w", err)
		}
		var revision struct {
			PreviousAddress string `gorm:"column:previous_main_address"`
			LeftBehind      string `gorm:"column:left_behind"`
		}
		if err := tx.Raw(`
			SELECT previous_main_address, left_behind::text AS left_behind FROM chain_signer_binding_revisions
			 WHERE blockchain_id = ? AND revision = ?`, request.NetworkID, rebound.Revision).Scan(&revision).Error; err != nil {
			return fmt.Errorf("read the re-bind: %w", err)
		}
		rebound.LeftBehind = []LeftBehind{}
		if err := json.Unmarshal([]byte(revision.LeftBehind), &rebound.LeftBehind); err != nil {
			return fmt.Errorf("read what the old treasury holds: %w", err)
		}
		rebound.NetworkID, rebound.PreviousAddress, rebound.Address = request.NetworkID, revision.PreviousAddress,
			derived.MainAddress
		rebound.Status, rebound.AuditEventID, rebound.ConsoleAuditEventID, rebound.ReboundBy = "pending_restart",
			auditID, request.ConsoleAuditEventID, person
		return nil
	})
	if err != nil {
		return ReboundTreasury{}, err
	}
	return rebound, nil
}

// The console writes this row as fiatless_admin right before it calls: it must record this very decision, once.
func rebindConsoleActor(tx *gorm.DB, networkID, eventID uuid.UUID, typed, reason string) (string, error) {
	var audit struct {
		ActorType, ActorID, Action, TargetID string
		Typed, Reason                        sql.NullString
		Fresh, Used                          bool
	}
	err := tx.Raw(`
		SELECT audit.actor_type, audit.actor_id, audit.action, audit.target_id,
		       audit.after_state ->> 'typed_suffix', audit.after_state ->> 'reason',
		       audit.occurred_at BETWEEN clock_timestamp() - interval '5 minutes' AND clock_timestamp(),
		       EXISTS (SELECT 1 FROM audit_events AS used
		                WHERE used.action = ? AND used.metadata ->> 'console_audit_event_id' = audit.id::text)
		  FROM audit_events AS audit WHERE audit.id = ?`, rebindAuditAction, eventID).
		Row().Scan(&audit.ActorType, &audit.ActorID, &audit.Action, &audit.TargetID, &audit.Typed, &audit.Reason,
		&audit.Fresh, &audit.Used)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: console audit event %s does not exist", ErrInvalidRebind, eventID)
	}
	if err != nil {
		return "", fmt.Errorf("read the console audit event: %w", err)
	}
	switch {
	case audit.ActorType != "admin_user" || audit.Action != rebindConsoleAction:
		return "", fmt.Errorf("%w: audit event %s is not a console decision to re-bind a treasury", ErrInvalidRebind,
			eventID)
	case !strings.EqualFold(audit.TargetID, networkID.String()) || audit.Typed.String != typed ||
		audit.Reason.String != reason:
		return "", fmt.Errorf("%w: console audit event %s records another decision", ErrInvalidRebind, eventID)
	case !audit.Fresh:
		return "", fmt.Errorf("%w: console audit event %s is not from the last few minutes", ErrInvalidRebind, eventID)
	case audit.Used:
		return "", fmt.Errorf("%w: console audit event %s was already used", ErrInvalidRebind, eventID)
	}
	return audit.ActorID, nil
}
