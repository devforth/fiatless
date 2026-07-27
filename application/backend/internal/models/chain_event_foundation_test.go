package models

import "testing"

func TestChainEventFoundationEnums(t *testing.T) {
	t.Parallel()

	standards := []AssetStandard{
		AssetStandardNative,
		AssetStandardEVMERC20,
		AssetStandardTronTRC10,
		AssetStandardTronTRC20,
		AssetStandardSolanaSPL,
		AssetStandardSolanaToken2022,
		AssetStandardXRPLIssued,
		AssetStandardLegacyContract,
	}
	for _, standard := range standards {
		if !standard.Valid() {
			t.Fatalf("supported asset standard %q reported invalid", standard)
		}
	}
	if AssetStandard("unsupported").Valid() {
		t.Fatal("unsupported asset standard reported valid")
	}

	for _, status := range []ChainBlockStatus{
		ChainBlockStatusObserved,
		ChainBlockStatusCanonical,
		ChainBlockStatusOrphaned,
		ChainBlockStatusSkipped,
	} {
		if !status.Valid() {
			t.Fatalf("supported block status %q reported invalid", status)
		}
	}
	if ChainBlockStatus("invalid").Valid() {
		t.Fatal("invalid block status reported valid")
	}

	for _, finality := range []ChainFinality{
		ChainFinalityProvisional,
		ChainFinalityConfirmed,
		ChainFinalityFinalized,
	} {
		if !finality.Valid() {
			t.Fatalf("supported finality %q reported invalid", finality)
		}
	}
	if ChainFinality("invalid").Valid() {
		t.Fatal("invalid finality reported valid")
	}

	for _, source := range []ChainEventSource{ChainEventSourceNode, ChainEventSourceIndexer} {
		if !source.Valid() {
			t.Fatalf("supported event source %q reported invalid", source)
		}
	}
	if ChainEventSource("invalid").Valid() {
		t.Fatal("invalid event source reported valid")
	}

	for _, status := range []ChainEventStatus{
		ChainEventStatusObserved,
		ChainEventStatusCanonical,
		ChainEventStatusOrphaned,
	} {
		if !status.Valid() {
			t.Fatalf("supported event status %q reported invalid", status)
		}
	}
	if ChainEventStatus("invalid").Valid() {
		t.Fatal("invalid event status reported valid")
	}

	for _, kind := range []ChainEffectKind{
		ChainEffectKindBalanceDelta,
		ChainEffectKindFee,
		ChainEffectKindUTXOCreated,
		ChainEffectKindUTXOSpent,
	} {
		if !kind.Valid() {
			t.Fatalf("supported effect kind %q reported invalid", kind)
		}
	}
	if ChainEffectKind("invalid").Valid() {
		t.Fatal("invalid effect kind reported valid")
	}
}
