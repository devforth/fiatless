package evm

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"fiatless/internal/historybackfill"
	"fiatless/pkg/services/etherscan"

	"github.com/google/uuid"
)

// A weaker, opt-in proxy: serving the boundary block does not prove the account or log index is complete.
const TerminalVerifierProviderBoundaryBlock = "provider_boundary_block"

// A verifier must never choose or move this boundary.
type TerminalVerificationRequest struct {
	BlockchainID      uuid.UUID
	ChainID           int64
	Provider          string
	Stream            string
	FrozenPosition    int64
	FrozenBlockHash   string
	AllowlistRevision int64
	// The wallet being walked; empty on the provisioning preflight, which names none.
	WalletID      uuid.UUID
	Address       string
	FloorPosition *int64
	Assets        AssetSnapshot
}

// IndexedThrough is a true index watermark only when the verifier's contract says so.
type TerminalEvidence struct {
	Verifier       string
	Provider       string
	ChainID        int64
	IndexedThrough int64
	BoundaryHash   string
}

type TerminalVerifier interface {
	Name() string
	VerifyTerminal(context.Context, TerminalVerificationRequest) (TerminalEvidence, error)
}

func VerifyTerminalCoverage(
	ctx context.Context,
	verifier TerminalVerifier,
	request TerminalVerificationRequest,
) (TerminalEvidence, error) {
	if interfaceNil(ctx) || interfaceNil(verifier) {
		return TerminalEvidence{}, errors.New("historical terminal verifier and context are required")
	}
	if err := ctx.Err(); err != nil {
		return TerminalEvidence{}, err
	}
	if request.BlockchainID == uuid.Nil || request.ChainID <= 0 ||
		request.Provider == "" || request.Provider != strings.TrimSpace(request.Provider) ||
		(request.Stream != StreamTxList && request.Stream != StreamTokenTx) ||
		request.FrozenPosition < 0 || request.AllowlistRevision <= 0 ||
		!validTerminalVerifierName(verifier.Name()) {
		return TerminalEvidence{}, errors.New("historical terminal verification request is invalid")
	}
	if _, err := fixedHex("frozen boundary block hash", request.FrozenBlockHash, 32); err != nil {
		return TerminalEvidence{}, err
	}
	evidence, err := verifier.VerifyTerminal(ctx, request)
	if err != nil {
		return TerminalEvidence{}, err
	}
	if err := validateTerminalEvidence(verifier.Name(), request, evidence); err != nil {
		return TerminalEvidence{}, err
	}
	return evidence, nil
}

type BoundaryBlockClient interface {
	GetBlockByNumber(context.Context, int64, int64) (etherscan.BlockIdentity, error)
}

type providerBoundaryBlockVerifier struct {
	client BoundaryBlockClient
}

func validTerminalVerifierName(name string) bool {
	if len(name) < 1 || len(name) > 64 {
		return false
	}
	for index, character := range name {
		if character >= 'a' && character <= 'z' || character >= '0' && character <= '9' {
			continue
		}
		if index > 0 && (character == '_' || character == '-' || character == '.' || character == ':') {
			continue
		}
		return false
	}
	return true
}

func NewProviderBoundaryBlockVerifier(client BoundaryBlockClient) (TerminalVerifier, error) {
	if interfaceNil(client) {
		return nil, errors.New("provider boundary-block verifier requires a client")
	}
	return &providerBoundaryBlockVerifier{client: client}, nil
}

func (v *providerBoundaryBlockVerifier) Name() string {
	return TerminalVerifierProviderBoundaryBlock
}

func (v *providerBoundaryBlockVerifier) VerifyTerminal(
	ctx context.Context,
	request TerminalVerificationRequest,
) (TerminalEvidence, error) {
	if v == nil || interfaceNil(v.client) {
		return TerminalEvidence{}, errors.New("provider boundary-block verifier is unavailable")
	}
	if request.BlockchainID == uuid.Nil || request.ChainID <= 0 || request.Provider != ProviderEtherscanV2 ||
		request.Stream == "" || request.FrozenPosition < 0 || request.AllowlistRevision <= 0 {
		return TerminalEvidence{}, errors.New("provider boundary-block verification request is invalid")
	}
	expectedHash, err := fixedHex("frozen boundary block hash", request.FrozenBlockHash, 32)
	if err != nil {
		return TerminalEvidence{}, err
	}
	block, err := v.client.GetBlockByNumber(ctx, request.ChainID, request.FrozenPosition)
	if err != nil {
		return TerminalEvidence{}, err
	}
	position, err := parseHexPosition("provider boundary block number", block.Number)
	if err != nil {
		return TerminalEvidence{}, err
	}
	blockHash, err := fixedHex("provider boundary block hash", block.Hash, 32)
	if err != nil {
		return TerminalEvidence{}, err
	}
	if position != request.FrozenPosition || blockHash != expectedHash {
		return TerminalEvidence{}, fmt.Errorf(
			"provider boundary block does not match frozen boundary: got %d/%s",
			position, blockHash,
		)
	}
	return TerminalEvidence{
		Verifier: TerminalVerifierProviderBoundaryBlock, Provider: request.Provider,
		ChainID: request.ChainID, IndexedThrough: position, BoundaryHash: blockHash,
	}, nil
}

// Etherscan publishes no index depth, so "nothing older" and "my index stops here" look the same:
// only an address this deployment allocated has a trusted floor; others fail permanently.
func (a *Adapter) verifyTerminal(
	ctx context.Context,
	job historybackfill.Job,
	boundary historybackfill.FrozenBoundary,
	snapshot AssetSnapshot,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Before the verifier: serving block H says nothing about the index floor.
	if job.HistoryFloorPosition == nil {
		return historybackfill.PermanentFailure("history_evm_untrusted_floor", fmt.Errorf(
			"deposit wallet %s has no recorded history floor, so an Etherscan page "+
				"that simply begins later cannot be told apart from an account index "+
				"that stops above this wallet's oldest activity; certifying it would "+
				"claim coverage of a range nothing has read, and a wallet marked "+
				"'completed' is never re-run and becomes sweepable. Let this "+
				"deployment allocate the address: allocation records the position it "+
				"activated at, and nothing on chain predates that",
			job.DepositWalletID))
	}
	if a == nil || interfaceNil(a.verifier) {
		return historybackfill.RetryableFailure(
			"history_evm_terminal_verifier_unconfigured",
			errors.New("historical provider has no configured terminal coverage verifier"),
		)
	}
	request := TerminalVerificationRequest{
		BlockchainID: job.BlockchainID, ChainID: a.chainID, Provider: job.Provider,
		Stream: job.Stream, FrozenPosition: boundary.Position,
		FrozenBlockHash: boundary.BlockHash, AllowlistRevision: job.AllowlistRevision,
		WalletID: job.WalletID, Address: job.Address, FloorPosition: job.HistoryFloorPosition, Assets: snapshot,
	}
	if _, err := VerifyTerminalCoverage(ctx, a.verifier, request); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		var named *historybackfill.SafeError
		if errors.As(err, &named) {
			// The last attempt names the node rather than a spent budget.
			if named.Code == nodeStateUnavailableCode && job.AttemptCount+1 >= job.MaxAttempts {
				return &historybackfill.SafeError{
					Code: nodeStateUnservableCode, PublicMessage: named.PublicMessage, Cause: err,
				}
			}
			return err
		}
		// Unprovable is permanent: retrying forever hides it at 'running', while 'failed' is resumable.
		if errors.Is(err, ErrTerminalCoverageUnprovable) {
			return historybackfill.PermanentFailure("history_evm_terminal_coverage_unprovable", err)
		}
		return historybackfill.RetryableFailure("history_evm_terminal_evidence_unavailable", err)
	}
	return nil
}

func validateTerminalEvidence(
	verifierName string,
	request TerminalVerificationRequest,
	evidence TerminalEvidence,
) error {
	boundaryHash, err := fixedHex("terminal evidence boundary hash", evidence.BoundaryHash, 32)
	if err != nil {
		return err
	}
	expectedHash, err := fixedHex("frozen boundary block hash", request.FrozenBlockHash, 32)
	if err != nil {
		return err
	}
	if evidence.Verifier != verifierName || evidence.Provider != request.Provider ||
		evidence.ChainID != request.ChainID {
		return errors.New("terminal evidence identity does not match history job")
	}
	if evidence.IndexedThrough < request.FrozenPosition {
		return fmt.Errorf(
			"historical provider is indexed through %d, below frozen boundary %d",
			evidence.IndexedThrough, request.FrozenPosition,
		)
	}
	if boundaryHash != expectedHash {
		return errors.New("terminal evidence block hash does not match frozen boundary")
	}
	return nil
}

var ErrTerminalCoverageUnprovable = errors.New(
	"terminal coverage cannot be proven by the configured verifier")

// Unlike a nil verifier (retryable "none configured"), this one refuses permanently, with its reason.
type unprovableTerminalVerifier struct {
	name   string
	reason string
}

func NewUnprovableTerminalVerifier(name, reason string) (TerminalVerifier, error) {
	if !validTerminalVerifierName(name) || strings.TrimSpace(reason) == "" {
		return nil, errors.New("an unprovable terminal verifier requires a valid name and a reason")
	}
	return &unprovableTerminalVerifier{name: name, reason: reason}, nil
}

func (v *unprovableTerminalVerifier) Name() string { return v.name }

func (v *unprovableTerminalVerifier) VerifyTerminal(
	ctx context.Context, request TerminalVerificationRequest,
) (TerminalEvidence, error) {
	if err := ctx.Err(); err != nil {
		return TerminalEvidence{}, err
	}
	return TerminalEvidence{}, fmt.Errorf(
		"%w: %s cannot prove that %s is indexed through block %d on chain %d — %s",
		ErrTerminalCoverageUnprovable, v.name, request.Stream,
		request.FrozenPosition, request.ChainID, v.reason)
}
