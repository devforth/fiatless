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

// TerminalVerifierProviderBoundaryBlock names the weaker, operator-approved
// proxy: the provider can serve the frozen boundary block, which does not
// prove its account or logs indexes are complete through it.
const TerminalVerifierProviderBoundaryBlock = "provider_boundary_block"

// TerminalVerificationRequest binds a provider coverage proof to the exact
// immutable job inputs. A verifier must never choose or move this boundary.
type TerminalVerificationRequest struct {
	BlockchainID      uuid.UUID
	ChainID           int64
	Provider          string
	Stream            string
	FrozenPosition    int64
	FrozenBlockHash   string
	AllowlistRevision int64
}

// TerminalEvidence is validated again by Adapter before a short provider page
// may advance its cursor. IndexedThrough is a true index watermark only when
// the verifier's contract says so.
type TerminalEvidence struct {
	Verifier       string
	Provider       string
	ChainID        int64
	IndexedThrough int64
	BoundaryHash   string
}

// TerminalVerifier is injectable so a provider with a real indexed-through
// contract can replace the boundary-block proxy. Nil fails closed and retries.
type TerminalVerifier interface {
	Name() string
	VerifyTerminal(context.Context, TerminalVerificationRequest) (TerminalEvidence, error)
}

// VerifyTerminalCoverage validates one verifier call end to end, for both the
// provisioning gate and the Adapter's terminal-page check.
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

// BoundaryBlockClient is the provider capability ProviderBoundaryBlockVerifier
// uses.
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

// NewProviderBoundaryBlockVerifier constructs the opt-in proxy verifier; it is
// never selected by default.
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

// verifyTerminal answers both halves of the terminal claim: the range is
// bounded above by a block the provider can serve, and its floor is one
// somebody can vouch for. Etherscan publishes no index depth, so "nothing
// older" and "my index stops here" are the same answer; only a wallet this
// deployment allocated has a floor below which the chain is empty by
// construction. A pre-existing address is refused permanently: retrying
// cannot change the answer, and 'failed' is what history-resume accepts.
func (a *Adapter) verifyTerminal(
	ctx context.Context,
	job historybackfill.Job,
	boundary historybackfill.FrozenBoundary,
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
	}
	_, err := VerifyTerminalCoverage(ctx, a.verifier, request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		// A verifier that can never answer is permanent; retrying it forever
		// leaves the job at 'running' and nobody looks. 'failed' is resumable.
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

// ErrTerminalCoverageUnprovable marks a verifier that cannot prove what
// marking history terminal asserts; permanent, never transient.
var ErrTerminalCoverageUnprovable = errors.New(
	"terminal coverage cannot be proven by the configured verifier")

// unprovableTerminalVerifier refuses every certification, with the reason. A
// nil verifier fails retryably as "none configured"; this one is configured,
// works, and proves something other than what completion claims, and the
// failure an operator reads must say so.
type unprovableTerminalVerifier struct {
	name   string
	reason string
}

// NewUnprovableTerminalVerifier builds a verifier that permanently refuses,
// naming itself in the failure.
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
