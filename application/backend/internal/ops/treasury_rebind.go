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

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
)

// Why the start-over door refused.
const (
	RebindNotHalted         = "network_not_halted"
	RebindTypedNameMismatch = "typed_name_mismatch"
	RebindPendingRestart    = "rebind_pending_restart"
	RebindPayoutInFlight    = "payout_in_flight"
	RebindNetworkBusy       = "network_busy"
	RebindRowsReferenced    = "rows_still_referenced"
)

const (
	rebindConsoleAction = "admin_console.treasury.start_over"
	rebindAuditAction   = "chain_signer_binding.start_over"
)

// Why a network may start over: its seed derives another treasury, or its test network was reset.
const (
	StartOverSeedChanged = "seed_changed"
	StartOverChainReset  = "chain_reset"
)

var errPendingRestart = RebindRefusal{Code: RebindPendingRestart, Message: "the treasury is already bound to the " +
	"address this seed derives; restart the api to resume the network"}

// The database's refusals, by the stable name each carries, and what the person reads.
var rebindRefusals = map[string]RebindRefusal{
	"rebind_changes_nothing": errPendingRestart,
	"start_over_refused_payout_in_flight": {Code: RebindPayoutInFlight, Message: "a payout or sweep on this network is " +
		"not finished: let it finish under the seed that signed it, or fail it, first"},
}

type RebindRefusal struct {
	Code    string
	Message string
}

func (r *RebindRefusal) Error() string { return r.Code + ": " + r.Message }

var (
	ErrInvalidRebind  = errors.New("invalid start over")
	ErrRebindNotFound = errors.New("no such network")
)

type RebindRequest struct {
	NetworkID uuid.UUID
	// The network's name as the person types it back.
	TypedName string
	Reason    string
	// The audit row the console wrote before calling; it names the person.
	ConsoleAuditEventID uuid.UUID
	// The API key that called.
	Operator string
}

// What the old treasury was last read to hold: it stays there, outside the ledger.
type LeftBehind struct {
	AssetID  uuid.UUID `json:"asset_id"`
	Amount   string    `json:"amount"`
	Position int64     `json:"position"`
	ReadAt   time.Time `json:"read_at"`
}

// A revision's left_behind as stored: the asset under its column's name.
func LeftBehindOf(stored string) ([]LeftBehind, error) {
	var rows []struct {
		ChainAssetID uuid.UUID `json:"chain_asset_id"`
		LeftBehind
	}
	if err := json.Unmarshal([]byte(stored), &rows); err != nil {
		return nil, err
	}
	left := make([]LeftBehind, len(rows))
	for i, row := range rows {
		left[i] = row.LeftBehind
		left[i].AssetID = row.ChainAssetID
	}
	return left, nil
}

type ReboundTreasury struct {
	NetworkID       uuid.UUID    `json:"network_id"`
	Revision        int          `json:"revision"`
	PreviousAddress string       `json:"previous_address"`
	Address         string       `json:"address"`
	Status          string       `json:"status"`
	LeftBehind      []LeftBehind `json:"left_behind"`
	// How many rows of the network each table lost.
	Removed             map[string]int64 `json:"removed"`
	AuditEventID        uuid.UUID        `json:"audit_event_id"`
	ConsoleAuditEventID uuid.UUID        `json:"console_audit_event_id"`
	By                  string           `json:"by"`
	At                  time.Time        `json:"at"`
}

// Starts a halted network over with this process's seed: every row of the network but its configuration goes, then
// it is bound to the treasury this seed derives; the api's next start scans it from the node's head. halt is this
// process's, nil when the network is not halted.
func StartNetworkOver(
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
	typed := strings.TrimSpace(request.TypedName)
	var rebound ReboundTreasury
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// A Count or the treasury branch beside this waits, or this waits for it.
		if err := treasurycustody.LockExclusive(tx, request.NetworkID); err != nil {
			return err
		}
		var network struct{ Name, Bound string }
		if err := tx.Raw(`
			SELECT `+sqlfrag.NetworkName("network")+` AS name, COALESCE(bound.main_address, '') AS bound
			  FROM blockchains AS network
			  LEFT JOIN chain_signer_bindings AS bound ON bound.blockchain_id = network.id
			 WHERE network.id = ?`, request.NetworkID).Scan(&network).Error; err != nil {
			return fmt.Errorf("read the network: %w", err)
		}
		if network.Name == "" {
			return ErrRebindNotFound
		}
		person, err := rebindConsoleActor(tx, request.NetworkID, request.ConsoleAuditEventID, typed, reason)
		if err != nil {
			return err
		}
		// A reset test network keeps its seed and binding: its node lost the chain the checkpoint is on.
		var reset bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM chain_sync_checkpoints WHERE blockchain_id = ? AND halt_reason = ?)`,
			request.NetworkID, scan.NodeHeadBelowCheckpoint).Row().Scan(&reset); err != nil {
			return fmt.Errorf("read the network's checkpoints: %w", err)
		}
		reseeded := halt != nil && halt.BlockchainID == request.NetworkID
		if !reseeded && !reset {
			return &RebindRefusal{Code: RebindNotHalted, Message: "this seed derives the bound treasury and the node " +
				"is on the chain the network was read on; nothing to start over"}
		}
		if typed != network.Name {
			return &RebindRefusal{Code: RebindTypedNameMismatch,
				Message: "type the network's name as listNetworks shows it: " + network.Name}
		}
		if reseeded && network.Bound == halt.Configured.MainAddress {
			refusal := errPendingRestart
			return &refusal
		}
		var removed string
		// Scan, not Row().Scan: db.Error reaches gorm's logger, so the refusal-arm record sees what it refuses.
		if err := tx.Raw(`SELECT public.purge_network_data(?, ?)::text`, request.NetworkID, !reseeded).
			Scan(&removed).Error; err != nil {
			return databaseRefusal("remove the network's rows", err)
		}
		rebound.Removed = map[string]int64{}
		if err := json.Unmarshal([]byte(removed), &rebound.Removed); err != nil {
			return fmt.Errorf("read what was removed: %w", err)
		}
		after, cause := map[string]any{"main_address": network.Bound}, StartOverChainReset
		if reseeded {
			derived := halt.Configured
			after, cause = map[string]any{
				"signer_profile": derived.Profile, "derivation_scheme": derived.DerivationScheme,
				"coin_type": derived.CoinType, "main_address": derived.MainAddress,
				"main_derivation_path": derived.MainDerivationPath,
			}, StartOverSeedChanged
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: person, Action: rebindAuditAction, TargetType: "blockchain", TargetID: request.NetworkID.String(),
			Before: map[string]any{"main_address": network.Bound}, After: after,
			Metadata: map[string]any{
				"reason": reason, "console_audit_event_id": request.ConsoleAuditEventID.String(), "api_key": operator,
				"removed": rebound.Removed, "halt": cause,
			},
		})
		if err != nil {
			return err
		}
		rebound.NetworkID, rebound.Status, rebound.AuditEventID, rebound.ConsoleAuditEventID, rebound.By =
			request.NetworkID, "pending_restart", auditID, request.ConsoleAuditEventID, person
		if err := tx.Raw(`SELECT occurred_at FROM audit_events WHERE id = ?`, auditID).Scan(&rebound.At).Error; err != nil {
			return fmt.Errorf("read when the network started over: %w", err)
		}
		rebound.At = rebound.At.UTC()
		if !reseeded {
			rebound.PreviousAddress, rebound.Address, rebound.LeftBehind = network.Bound, network.Bound, []LeftBehind{}
			return nil
		}
		derived := halt.Configured
		if err := tx.Raw(`SELECT public.rebind_chain_signer_binding(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			request.NetworkID, derived.Profile, derived.DerivationScheme, int64(derived.CoinType), derived.MainAddress,
			derived.MainDerivationPath, person, reason, auditID).Scan(&rebound.Revision).Error; err != nil {
			return databaseRefusal("re-bind the treasury", err)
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
		if rebound.LeftBehind, err = LeftBehindOf(revision.LeftBehind); err != nil {
			return fmt.Errorf("read what the old treasury holds: %w", err)
		}
		rebound.PreviousAddress, rebound.Address = revision.PreviousAddress, derived.MainAddress
		return nil
	})
	if err != nil {
		return ReboundTreasury{}, err
	}
	return rebound, nil
}

// A refusal the database named, a writer it waited for too long, or the failure as it is.
func databaseRefusal(step string, err error) error {
	if refused, ok := errors.AsType[*pgconn.PgError](err); ok {
		if refusal, ok := rebindRefusals[refused.ConstraintName]; ok {
			return &refusal
		}
		// The database names the tables whose rows something outside the purge still references.
		if refused.ConstraintName == "start_over_rows_still_referenced" {
			return &RebindRefusal{Code: RebindRowsReferenced, Message: refused.Message + "; nothing changed: " +
				"remove what references them, then start over"}
		}
		if refused.Code == "55P03" || refused.Code == "40P01" {
			return &RebindRefusal{Code: RebindNetworkBusy, Message: "another write on this network held its rows; " +
				"nothing changed, try again"}
		}
	}
	return fmt.Errorf("%s: %w", step, err)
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
		       audit.after_state ->> 'typed_name', audit.after_state ->> 'reason',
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
		return "", fmt.Errorf("%w: audit event %s is not a console decision to start a network over", ErrInvalidRebind,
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
