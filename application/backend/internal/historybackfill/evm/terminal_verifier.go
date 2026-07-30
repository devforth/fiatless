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

// TerminalVerifierProviderBoundaryBlock names the deliberately weaker,
// operator-approved proxy assumption implemented below. It proves that the
// same provider can serve the exact frozen boundary block; it does not prove
// that Etherscan's account or logs indexes are complete through that block.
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
// the verifier's documented contract says so. The provider-boundary verifier
// returns FrozenPosition and is explicitly only a proxy assumption.
type TerminalEvidence struct {
	Verifier       string
	Provider       string
	ChainID        int64
	IndexedThrough int64
	BoundaryHash   string
}

// TerminalVerifier is injectable so providers with a real indexed-through
// contract can replace the opt-in Etherscan boundary-block assumption. A nil
// verifier is the safe default: terminal progress fails closed and retries.
type TerminalVerifier interface {
	Name() string
	VerifyTerminal(context.Context, TerminalVerificationRequest) (TerminalEvidence, error)
}

// VerifyTerminalCoverage validates one verifier call end to end. Runtime
// provisioning uses it as a capability/coverage admission gate for the exact
// planned H boundary; Adapter uses the same function before accepting a short
// page as terminal.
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
		(request.Stream != StreamTxList && request.Stream != StreamTxListInternal && request.Stream != StreamTokenTx) ||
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

// BoundaryBlockClient is the historical, bounded provider capability used by
// ProviderBoundaryBlockVerifier. It is not a live head/scanner dependency.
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

// NewProviderBoundaryBlockVerifier constructs an opt-in terminal verifier.
// Operators must approve this weaker proxy assumption in the mainnet ADR; the
// constructor is never selected automatically by Config defaults.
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

func (a *Adapter) verifyTerminal(
	ctx context.Context,
	job historybackfill.Job,
	boundary frozenBoundary,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a == nil || interfaceNil(a.verifier) {
		return retryableFailure(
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
		// PERMANENT, not retryable. "The provider is briefly unreachable" and
		// "this verifier can never answer the question" both stop a job here, but
		// only one of them is worth asking again. Retrying the second forever is
		// how an activation sits at 'running' indefinitely while looking healthy —
		// and history that never resolves is history that never gets an operator's
		// attention either.
		//
		// The wallet lands in 'failed', which is the truthful answer and also the
		// operable one: it is the status the resume command accepts, so an operator
		// who configures a verifier that CAN prove the range can restart the job.
		if errors.Is(err, ErrTerminalCoverageUnprovable) {
			return permanentFailure("history_evm_terminal_coverage_unprovable", err)
		}
		return retryableFailure("history_evm_terminal_evidence_unavailable", err)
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

// ErrTerminalCoverageUnprovable marks a verifier that cannot prove what marking
// history terminal asserts. It is a PERMANENT condition, not a transient one:
// retrying asks the same provider the same unanswerable question forever, and a
// lane that retries forever is indistinguishable from a lane with nothing to do.
var ErrTerminalCoverageUnprovable = errors.New(
	"terminal coverage cannot be proven by the configured verifier")

// unprovableTerminalVerifier refuses every certification, with the reason.
//
// # Why this exists rather than simply having no verifier
//
// A nil verifier already fails closed, but it fails RETRYABLY and says only that
// none is configured — which reads as a misconfiguration an operator should fix
// by setting one. This is the opposite situation: a verifier IS configured, it
// works, and what it proves is not what completion claims. The distinction has to
// survive into the failure an operator reads, or they will "fix" it by
// configuring the very verifier that is insufficient.
type unprovableTerminalVerifier struct {
	name   string
	reason string
}

// NewUnprovableTerminalVerifier builds a verifier that permanently refuses.
//
// The name is carried through so the failure names the verifier that was
// selected, not a generic one: an operator has to be able to tell WHICH of their
// choices cannot certify the range they asked for.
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
