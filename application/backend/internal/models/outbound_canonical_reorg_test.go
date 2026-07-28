package models

import "testing"

func TestOutboundCanonicalReorgModelContract(t *testing.T) {
	t.Parallel()

	for _, status := range []OutboundCanonicalReorgStatus{
		OutboundCanonicalReorgStatusOpen,
		OutboundCanonicalReorgStatusReappeared,
		OutboundCanonicalReorgStatusOperatorAttention,
		OutboundCanonicalReorgStatusResolved,
	} {
		if !status.Valid() {
			t.Fatalf("status %q is invalid", status)
		}
	}
	if OutboundCanonicalReorgStatus("invalid").Valid() ||
		OutboundCanonicalReorgStatusOpen.Terminal() ||
		OutboundCanonicalReorgStatusReappeared.Terminal() ||
		!OutboundCanonicalReorgStatusOperatorAttention.Terminal() ||
		!OutboundCanonicalReorgStatusResolved.Terminal() {
		t.Fatal("canonical reorg status validity/terminal contract changed")
	}

	for _, purpose := range []OutboundCanonicalReorgAccountPurpose{
		OutboundCanonicalReorgAccountPurposePrincipal,
		OutboundCanonicalReorgAccountPurposeNetworkFee,
		OutboundCanonicalReorgAccountPurposeAccountRent,
	} {
		if !purpose.Valid() {
			t.Fatalf("purpose %q is invalid", purpose)
		}
	}
	if OutboundCanonicalReorgAccountPurpose("invalid").Valid() {
		t.Fatal("invalid canonical reorg account purpose accepted")
	}

	for _, role := range []OutboundCanonicalReorgPostingRole{
		OutboundCanonicalReorgPostingRoleOrphanReversal,
		OutboundCanonicalReorgPostingRoleReappearanceRedebit,
	} {
		if !role.Valid() {
			t.Fatalf("posting role %q is invalid", role)
		}
	}
	if OutboundCanonicalReorgPostingRole("invalid").Valid() {
		t.Fatal("invalid canonical reorg posting role accepted")
	}

	if (OutboundCanonicalReorgCase{}).TableName() != "outbound_canonical_reorg_cases" ||
		(OutboundCanonicalReorgAccountFence{}).TableName() != "outbound_canonical_reorg_account_fences" ||
		(OutboundCanonicalReorgPostingLink{}).TableName() != "outbound_canonical_reorg_posting_links" {
		t.Fatal("canonical reorg table mapping changed")
	}
}
