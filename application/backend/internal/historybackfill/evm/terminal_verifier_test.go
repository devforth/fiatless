package evm

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"fiatless/pkg/services/etherscan"
)

type boundaryBlockClientStub struct {
	block    etherscan.BlockIdentity
	err      error
	chainID  int64
	position int64
	calls    int
}

func (c *boundaryBlockClientStub) GetBlockByNumber(
	_ context.Context,
	chainID int64,
	position int64,
) (etherscan.BlockIdentity, error) {
	c.calls++
	c.chainID = chainID
	c.position = position
	return c.block, c.err
}

func terminalRequest() TerminalVerificationRequest {
	return TerminalVerificationRequest{
		BlockchainID: testBlockchainID, ChainID: 1, Provider: ProviderEtherscanV2,
		Stream: StreamTxList, FrozenPosition: 100, FrozenBlockHash: testBlock100,
		AllowlistRevision: 7,
	}
}

func TestProviderBoundaryBlockVerifierRequiresExactFrozenIdentity(t *testing.T) {
	tests := []struct {
		name  string
		block etherscan.BlockIdentity
		err   error
	}{
		{
			name:  "exact boundary",
			block: etherscan.BlockIdentity{Number: "0x64", Hash: testBlock100},
		},
		{
			name:  "position mismatch",
			block: etherscan.BlockIdentity{Number: "0x63", Hash: testBlock100},
			err:   errors.New("mismatch"),
		},
		{
			name:  "hash mismatch",
			block: etherscan.BlockIdentity{Number: "0x64", Hash: testBlock99},
			err:   errors.New("mismatch"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := &boundaryBlockClientStub{block: test.block}
			verifier, err := NewProviderBoundaryBlockVerifier(client)
			if err != nil {
				t.Fatalf("new verifier: %v", err)
			}
			evidence, err := verifier.VerifyTerminal(context.Background(), terminalRequest())
			if test.err != nil {
				if err == nil {
					t.Fatalf("mismatched boundary returned evidence %+v", evidence)
				}
				return
			}
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			if evidence.Verifier != TerminalVerifierProviderBoundaryBlock ||
				evidence.Provider != ProviderEtherscanV2 || evidence.ChainID != 1 ||
				evidence.IndexedThrough != 100 || evidence.BoundaryHash != testBlock100 {
				t.Fatalf("evidence = %+v", evidence)
			}
			if client.calls != 1 || client.chainID != 1 || client.position != 100 {
				t.Fatalf("boundary request = calls:%d chain:%d position:%d", client.calls, client.chainID, client.position)
			}
		})
	}
}

func TestProviderBoundaryBlockVerifierPropagatesProviderFailure(t *testing.T) {
	client := &boundaryBlockClientStub{err: etherscan.ErrUnsupportedChain}
	verifier, err := NewProviderBoundaryBlockVerifier(client)
	if err != nil {
		t.Fatal(err)
	}
	_, err = verifier.VerifyTerminal(context.Background(), terminalRequest())
	if !errors.Is(err, etherscan.ErrUnsupportedChain) {
		t.Fatalf("error = %v", err)
	}
}

func TestTerminalVerifierConfigurationIsExplicitAndStrict(t *testing.T) {
	var nilClient *boundaryBlockClientStub
	if _, err := NewProviderBoundaryBlockVerifier(nilClient); err == nil {
		t.Fatal("typed-nil provider client was accepted")
	}

	for _, name := range []string{"Provider Boundary Block", "provider\nboundary", "_provider", string(make([]byte, 65))} {
		invalid := &terminalVerifierStub{name: name}
		if _, err := (Config{TerminalVerifier: invalid}).withDefaults(); err == nil {
			t.Fatalf("noncanonical verifier name %q was accepted", name)
		}
	}

	config, err := (Config{}).withDefaults()
	if err != nil {
		t.Fatalf("safe defaults: %v", err)
	}
	if config.TerminalVerifier != nil {
		t.Fatal("safe defaults silently selected a terminal verifier")
	}
}

func TestVerifyTerminalCoverageValidatesRequestAndEvidence(t *testing.T) {
	verifier := acceptingTerminalVerifier()
	evidence, err := VerifyTerminalCoverage(context.Background(), verifier, terminalRequest())
	if err != nil || evidence.IndexedThrough != 100 || evidence.BoundaryHash != testBlock100 {
		t.Fatalf("validated terminal coverage = %+v, err %v", evidence, err)
	}

	invalidRequest := terminalRequest()
	invalidRequest.Stream = "legacy-wallet-sync"
	before := verifier.calls.Load()
	if _, err := VerifyTerminalCoverage(context.Background(), verifier, invalidRequest); err == nil {
		t.Fatal("invalid terminal coverage request was accepted")
	}
	if verifier.calls.Load() != before {
		t.Fatal("invalid terminal coverage request reached verifier")
	}

	badEvidence := acceptingTerminalVerifier()
	badEvidence.verify = func(_ context.Context, request TerminalVerificationRequest) (TerminalEvidence, error) {
		return TerminalEvidence{
			Verifier: badEvidence.name, Provider: request.Provider, ChainID: request.ChainID,
			IndexedThrough: request.FrozenPosition, BoundaryHash: testBlock99,
		}, nil
	}
	if _, err := VerifyTerminalCoverage(context.Background(), badEvidence, terminalRequest()); err == nil {
		t.Fatal("mismatched terminal evidence was accepted")
	}
}

// The two halves differ only in HistoryFloorPosition.
func TestAWalletWithNoRecordedFloorIsNeverCertified(t *testing.T) {
	// Positive control: the same short page with a floor completes.
	chain := newNodeChain(t)
	verifier := acceptingTerminalVerifier()
	adapter, _ := testAdapterWithVerifier(
		t, chain, StreamTxList, 10, nativeSnapshot(), verifier,
		func(w http.ResponseWriter, _ *http.Request) { writeEnvelope(w, "[]") },
	)
	allocated := testJob(t, chain, StreamTxList)
	if allocated.HistoryFloorPosition == nil {
		t.Fatal("the allocated-wallet fixture carries no floor, so the control below " +
			"proves nothing about the refusal")
	}
	page, err := adapter.FetchPage(context.Background(), allocated)
	if err != nil || !page.Done {
		t.Fatalf("an allocated wallet did not complete: done=%v err=%v", page.Done, err)
	}
	if verifier.calls.Load() != 1 {
		t.Fatalf("terminal verifier calls = %d for the allocated wallet, want 1",
			verifier.calls.Load())
	}

	enrolled := testJob(t, chain, StreamTxList)
	enrolled.HistoryFloorPosition = nil

	refusing := acceptingTerminalVerifier()
	adapter2, _ := testAdapterWithVerifier(
		t, chain, StreamTxList, 10, nativeSnapshot(), refusing,
		func(w http.ResponseWriter, _ *http.Request) { writeEnvelope(w, "[]") },
	)
	page, err = adapter2.FetchPage(context.Background(), enrolled)
	if err == nil {
		t.Fatalf("a wallet with no recorded floor was certified complete: %+v", page)
	}
	safe := safeFailure(t, err)
	if safe.Retryable {
		t.Fatalf("failure is retryable (%+v); the job would ask the same unanswerable "+
			"question forever and sit at 'running' instead of reaching an operator", safe)
	}
	if safe.Code != "history_evm_untrusted_floor" {
		t.Fatalf("failure code = %q, want history_evm_untrusted_floor", safe.Code)
	}
	if refusing.calls.Load() != 0 {
		t.Fatalf("terminal coverage was verified %d times for a wallet that cannot be "+
			"certified either way", refusing.calls.Load())
	}
}
