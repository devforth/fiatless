package solanaoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A sweep planned to the treasury a re-bind has since replaced ends at its claim, unsigned and uncharged: the lane
// still holds the old treasury's key until a restart, and would co-sign the deposit's money into it.
func TestASolanaSweepToATreasuryReboundSinceItWasPlannedEndsAtItsClaim(t *testing.T) {
	s := newSweepFixture(t)
	id := s.sweep(t, s.token.assetID, "25", sweepFee)
	successor := seedKey(t, s.generator, 1).Address()
	audit := uuid.New()
	mustExec(t, s.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'system', 'rebind-test', 'chain_signer_binding.rebind', 'blockchain', ?, '{}'::jsonb, now())`,
		audit, s.blockchainID.String())
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO chain_signer_binding_revisions (blockchain_id, revision, previous_signer_profile,
			       previous_derivation_scheme, previous_coin_type, previous_main_address, previous_main_derivation_path,
			       signer_profile, derivation_scheme, coin_type, main_address, main_derivation_path, audit_event_id,
			       created_by, change_reason)
			VALUES (?, 1, 'local', 'ed25519', 501, ?, 'm/44h/501h/0h', 'local', 'ed25519', 501, ?, 'm/44h/501h/1h',
			       ?, 'dba', 'hand edit')`,
			s.blockchainID, s.treasury.Address(), successor, audit).Error; err != nil {
			return err
		}
		return tx.Exec(`UPDATE chain_signer_bindings SET main_address = ?, main_derivation_path = 'm/44h/501h/1h',
			created_by = 'dba', change_reason = 'hand edit' WHERE blockchain_id = ?`, successor, s.blockchainID).Error
	}); err != nil {
		t.Fatalf("re-bind the treasury: %v", err)
	}
	// The state first: past a missing load check only the intent's fee-payer fence would stop the signing.
	err := s.cycle(t)
	if got := s.state(t, id); got != "failed/1/"+outbound.SweepNotAdmittedCode+"/0/1" {
		t.Fatalf("the sweep to the old treasury is %s (cycle: %v), want ended at its claim", got, err)
	}
	if err != nil {
		t.Fatalf("a cycle over the sweep = %v, want it ended quietly", err)
	}
	if got := s.holds(t, id); got != "-" || s.node.sent != 0 {
		t.Fatalf("the sweep to the old treasury holds %s and sent %d, want nothing", got, s.node.sent)
	}
}
