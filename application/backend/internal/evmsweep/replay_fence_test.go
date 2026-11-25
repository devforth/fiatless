package evmsweep

import "testing"

// eip155_chain_id allows only NULL or a positive value, so Go's zero (no fence) must be stored as NULL.
func TestStoredReplayFenceTurnsZeroIntoNull(t *testing.T) {
	t.Parallel()
	if got := storedReplayFence(0); got != nil {
		t.Fatalf("zero produced %v, want nil", *got)
	}
	fence := storedReplayFence(56)
	if fence == nil || *fence != 56 {
		t.Fatalf("56 produced %v, want a pointer to 56", fence)
	}
	// Distinct calls must not share storage, or rows built in one loop all carry the last fence.
	first, second := storedReplayFence(1), storedReplayFence(2)
	if first == second || *first == *second {
		t.Fatal("storedReplayFence returned aliased pointers")
	}
}

// A stored NULL must not match a derived EVM chain id: chain id zero signs for every EVM chain.
func TestSameReplayFenceBindsBothDirections(t *testing.T) {
	t.Parallel()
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
		// Zero is never legal in storage, so it must not pass as the no-fence case.
		"stored zero against no fence": {stored: fence(0), derived: 0, want: false},
	} {
		if got := sameReplayFence(testCase.stored, testCase.derived); got != testCase.want {
			t.Fatalf("%s: sameReplayFence = %v, want %v", name, got, testCase.want)
		}
	}
}

func TestChainIDFromAgreesWithStoredReplayFence(t *testing.T) {
	t.Parallel()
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
	if sameReplayFence(storedReplayFence(evmChainID), tronChainID) ||
		sameReplayFence(storedReplayFence(tronChainID), evmChainID) {
		t.Fatal("an EVM fence and a Tron no-fence compare equal")
	}
}

func TestSameOptionalFenceComparesValuesNotAddresses(t *testing.T) {
	t.Parallel()
	first, second := int64(56), int64(56)
	if &first == &second {
		t.Fatal("the test's own premise is broken: the pointers are identical")
	}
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
