package evmsweep

import "testing"

// TestStoredReplayFenceTurnsZeroIntoNull pins the reason this helper exists.
//
// Migration 34 dropped NOT NULL from eip155_chain_id but KEPT its `> 0` CHECK.
// That makes three values distinguishable and only two of them legal: a positive
// fence, or NULL. Zero -- which is what this package uses in Go to mean "this
// family has no fence" -- is a write the database refuses outright.
//
// Before this helper, persistNativeObservation passed the claim's int64 straight
// into the insert, so the first Tron observation would have been rejected by a
// CHECK named after a chain id, on a row whose problem was that its chain has no
// chain id.
func TestStoredReplayFenceTurnsZeroIntoNull(t *testing.T) {
	if got := storedReplayFence(0); got != nil {
		t.Fatalf("zero produced %v, want nil", *got)
	}
	fence := storedReplayFence(56)
	if fence == nil || *fence != 56 {
		t.Fatalf("56 produced %v, want a pointer to 56", fence)
	}
	// Distinct calls must not share storage: two rows built in one loop would
	// otherwise both end up carrying whichever fence was written last.
	first, second := storedReplayFence(1), storedReplayFence(2)
	if first == second || *first == *second {
		t.Fatal("storedReplayFence returned aliased pointers")
	}
}

// TestSameReplayFenceBindsBothDirections is the read-side half of the pairing
// rule, and every case here is one a naive comparison gets wrong.
//
// The dangerous case is the last one: a stored NULL against a derived EVM chain
// id. Written as `deref-or-zero != derived` that comparison would accept the
// NULL, meaning an EVM plan could pass validation with no cross-chain replay
// commitment recorded — and the signing boundary would then be handed a zero
// chain id, which produces an EIP-155 signature valid on every EVM chain at once.
func TestSameReplayFenceBindsBothDirections(t *testing.T) {
	fence := func(value int64) *int64 { return &value }

	for name, testCase := range map[string]struct {
		stored  *int64
		derived int64
		want    bool
	}{
		"EVM fence matches":            {stored: fence(56), derived: 56, want: true},
		"EVM fence differs":            {stored: fence(56), derived: 1, want: false},
		"no fence, no derived fence":   {stored: nil, derived: 0, want: true},
		"stored fence, none derived":   {stored: fence(56), derived: 0, want: false},
		"no stored fence, EVM derived": {stored: nil, derived: 56, want: false},
		// Zero can never legally be stored, but if it ever were, it must not
		// silently satisfy the no-fence case: that would let a row the CHECK
		// should have refused read as a valid non-EVM row.
		"stored zero against no fence": {stored: fence(0), derived: 0, want: false},
	} {
		if got := sameReplayFence(testCase.stored, testCase.derived); got != testCase.want {
			t.Fatalf("%s: sameReplayFence = %v, want %v", name, got, testCase.want)
		}
	}
}

// TestChainIDFromAgreesWithStoredReplayFence ties the two ends together: what
// chainIDFrom derives for a family is exactly what storedReplayFence will write,
// so a round trip through the database preserves the family's meaning.
func TestChainIDFromAgreesWithStoredReplayFence(t *testing.T) {
	evmChainID, err := EIP155Profile.chainIDFrom("56")
	if err != nil {
		t.Fatalf("derive an EVM chain id: %v", err)
	}
	if stored := storedReplayFence(evmChainID); stored == nil || *stored != 56 {
		t.Fatalf("an EVM chain id did not survive storage: %v", stored)
	}
	if !sameReplayFence(storedReplayFence(evmChainID), evmChainID) {
		t.Fatal("an EVM fence does not match itself after a round trip")
	}

	tronChainID, err := TronProfile.chainIDFrom("0x2b6653dc")
	if err != nil {
		t.Fatalf("derive a Tron chain id: %v", err)
	}
	if stored := storedReplayFence(tronChainID); stored != nil {
		t.Fatalf("a Tron network produced a stored fence: %v", *stored)
	}
	if !sameReplayFence(storedReplayFence(tronChainID), tronChainID) {
		t.Fatal("a Tron no-fence does not match itself after a round trip")
	}
	// And the two must not be interchangeable in either direction.
	if sameReplayFence(storedReplayFence(evmChainID), tronChainID) ||
		sameReplayFence(storedReplayFence(tronChainID), evmChainID) {
		t.Fatal("an EVM fence and a Tron no-fence compare equal")
	}
}

// TestSameOptionalFenceComparesValuesNotAddresses is a regression on a bug the
// compiler cannot catch.
//
// `left == right` on two *int64 is legal Go that compares ADDRESSES. When
// eip155_chain_id became nullable, the read-back equality checks that guard every
// plan insert kept comparing the field directly — so two distinct pointers to the
// same chain id compared unequal, every insert reported "conflicts with persisted
// evidence", and 47 tests failed at once.
//
// Failing loudly was luck: those particular call sites happen to have a read-back
// check. The same mistake in a path without one would have compared unequal
// forever with no error anywhere.
func TestSameOptionalFenceComparesValuesNotAddresses(t *testing.T) {
	first, second := int64(56), int64(56)
	if &first == &second {
		t.Fatal("the test's own premise is broken: the pointers are identical")
	}
	// The whole point: distinct addresses, equal values.
	if !sameOptionalFence(&first, &second) {
		t.Fatal("two pointers to the same chain id compared unequal")
	}

	other := int64(1)
	if sameOptionalFence(&first, &other) {
		t.Fatal("different chain ids compared equal")
	}
	if !sameOptionalFence(nil, nil) {
		t.Fatal("two absent fences compared unequal")
	}
	if sameOptionalFence(&first, nil) || sameOptionalFence(nil, &first) {
		t.Fatal("a fence and an absent fence compared equal")
	}
}
