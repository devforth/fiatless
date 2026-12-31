package sweeps

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"gorm.io/gorm"
)

// One wallet's asset as the planner hands it to its family: the holding, with the ledger's confirmed balance at the
// block in place of a ceiling, which the family sets from what its node shows.
type Candidate struct {
	Holding
	Confirmed *big.Int
	Native    bool
	// What the ledger confirmed of the source's coin, nil with HOLD_PAYMENTS off, and what its held payments own of it.
	Coin, HeldCoin *big.Int
}

// A family prices a candidate off the database: it reads its node and answers a plan or an answered verdict, a
// *NodeError or ErrNetworkFeeOverLimit the pass waits out uncharged, or an error of the wallet's own.
type Family interface {
	Price(ctx context.Context, candidate Candidate) (Plan, error)
}

// A family whose treasury pays every sweep's fee (Solana): while it cannot pay one more of the asset's, every wallet
// of the asset answers fee_payer_short, unpriced and uncharged; ErrTreasuryAccountUnusable holds the token unpriced.
type FeePayerProber interface {
	FeePayerShort(ctx context.Context, db *gorm.DB, token Holding) (bool, error)
}

// A family whose tokens can refuse the treasury (EVM, Tron): whether the token refuses the treasury's own transfer, as
// under a freeze of the treasury or a pause, since tokens swept into a frozen treasury never pay out.
type TreasuryProber interface {
	RefusesTheTreasury(ctx context.Context, token Holding) (bool, error)
}

// The node did not answer, answered as another network, or shows less than the ledger: never the wallet's fault.
type NodeError struct{ Cause error }

// Log-safe: a provider URL is cut to its host, as its path may carry a key.
func (e *NodeError) Error() string {
	return "the sweep planning node did not answer: " + httpclient.Redact(e.Cause).Error()
}

func (e *NodeError) Unwrap() error { return e.Cause }

var ErrBehindLedger = errors.New("the node shows less than the ledger confirmed")

// The network's own fee is over the operator's limit, whatever the wallet: the asset's pass waits, and no wallet gets a
// verdict, which would hold it for an hour after the fee fell.
var ErrNetworkFeeOverLimit = errors.New("the network's fee is over its limit")

// The treasury's own account for a token cannot receive it, as under the issuer's freeze: the token's sweeps wait.
var ErrTreasuryAccountUnusable = errors.New("the treasury's own account for the token cannot receive it")

func nodeError(err error) error {
	if err == nil {
		return nil
	}
	return &NodeError{Cause: err}
}

// Nothing persists a quote's start any more: the claim prices again.
func wallClock() (time.Time, error) { return time.Now(), nil }

// The node's identity asked once per pass, not once per wallet.
func identifyOncePerPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, identifiedKey{}, new(sync.Map))
}

// A verdict read from a node that shows less than the ledger is the node's, not the wallet's: none is written. A held
// payment waits for such a node too: it would leave short, once and for good.
func answered(candidate Candidate, plan Plan, err error, node *big.Int) (Plan, error) {
	// The operator's own ceiling, not a node that did not answer: the wallet waits, the pass goes on.
	if errors.Is(err, evmoutbound.ErrFeeOverCeiling) {
		plan, err = Plan{Verdict: VerdictFeeAboveCap}, nil
	}
	if errors.Is(err, evmoutbound.ErrGasPriceOverCeiling) {
		return Plan{}, ErrNetworkFeeOverLimit
	}
	if err == nil && (plan.Verdict != VerdictTransfer || candidate.returned()) && node.Cmp(candidate.Confirmed) < 0 {
		return Plan{}, &NodeError{Cause: ErrBehindLedger}
	}
	return plan, err
}

// What EVM planning reads: the pricing calls and the source's balances, all at the canonical confirmed block.
type EVMNode interface {
	ERC20PlanningRPC
	ERC20BalanceRPC
}

type EVMFamily struct {
	Node    EVMNode
	Network EVMNetwork
}

func (f EVMFamily) Price(ctx context.Context, c Candidate) (Plan, error) {
	h := c.Holding
	if c.Native {
		balance, err := ReadEVMNative(ctx, f.Network.BlockchainID, f.Network.ChainID, f.Node, h.Source, h.BlockHash)
		if err != nil {
			return Plan{}, nodeError(err)
		}
		h.Ceiling = Lower(c.Confirmed, balance)
		plan, err := PriceEVMNative(ctx, f.Node, f.Network, h, wallClock)
		return answered(c, plan, evmUnanswered(err), balance)
	}
	token, native, err := ReadERC20(ctx, f.Network.BlockchainID, f.Network.ChainID, f.Node, h.Source, h.Token,
		h.BlockHash)
	if err != nil {
		return Plan{}, nodeError(err)
	}
	// The node's, by address: a top-up's credit at a token-only address names no wallet.
	h.Ceiling, h.NativeCeiling = Lower(c.Confirmed, token), outbound.FreeCoin(native, c.Coin, c.HeldCoin)
	plan, err := PriceERC20(ctx, f.Node, f.Network, h, wallClock)
	if evmoutbound.IsTokenRefusal(err) {
		return Plan{Verdict: VerdictTokenRefused}, nil
	}
	return answered(c, plan, evmUnanswered(err), token)
}

// A call that failed or a node that answered as another network waits; a code-holding source does not.
func evmUnanswered(err error) error {
	var native *NativePlanningRPCError
	var token *ERC20PlanningRPCError
	if errors.As(err, &native) || errors.As(err, &token) || errors.Is(err, ErrNativePlanNode) ||
		errors.Is(err, ErrERC20PlanNode) {
		return nodeError(err)
	}
	return err
}

func (f EVMFamily) RefusesTheTreasury(ctx context.Context, token Holding) (bool, error) {
	treasury, contract := common.HexToAddress(token.Treasury), common.HexToAddress(token.Token)
	block := common.HexToHash(strings.ToLower(token.BlockHash))
	refused, err := RefusesTheTreasury(func(amount *big.Int) ([]byte, error) {
		return ERC20TransferData(treasury, amount)
	}, func(data []byte) (bool, error) {
		_, err := f.Node.CallAtCanonicalHash(ctx, ethereum.CallMsg{From: treasury, To: &contract, Data: data}, block)
		if evmoutbound.IsTokenRefusal(err) {
			return true, nil
		}
		return false, err
	})
	return refused, nodeError(err)
}

// What Tron planning reads, all at the node's head: Tron serves no historical state.
type TronNode interface {
	TronPricingRPC
	TRC20BalanceAtHead(ctx context.Context, contract, holder string) (*big.Int, error)
}

type TronFamily struct {
	Node    TronNode
	Network ReferenceNetwork
	// TRON_OUTBOUND_FEE_LIMIT_SUN, which caps a token leg's fee limit; zero leaves it uncapped.
	FeeLimitSun int64
}

func (f TronFamily) Price(ctx context.Context, c Candidate) (Plan, error) {
	h := c.Holding
	// The ledger's balance is what moves: the head only has to cover it.
	h.Ceiling = c.Confirmed
	trx := func(ctx context.Context) (*big.Int, error) { return f.Node.AccountBalanceAtHead(ctx, h.Source) }
	if c.Native {
		if _, err := ReadHead(ctx, f.Network, f.Node, trx, c.Confirmed, ErrTronPlanningNode, ErrBehindLedger); err != nil {
			return Plan{}, nodeError(err)
		}
		plan, err := PriceTronNative(ctx, f.Node, f.Network, h, wallClock)
		return plan, nodeError(err)
	}
	token := func(ctx context.Context) (*big.Int, error) { return f.Node.TRC20BalanceAtHead(ctx, h.Token, h.Source) }
	_, native, err := ReadHeadToken(ctx, f.Network, f.Node, token, nil, trx, c.Confirmed, ErrTronTRC20PlanNode,
		ErrBehindLedger)
	if err != nil {
		return Plan{}, nodeError(err)
	}
	h.NativeCeiling = outbound.FreeCoin(native, c.Coin, c.HeldCoin)
	plan, err := PriceTronTRC20(ctx, f.Node, f.Network, f.FeeLimitSun, h, wallClock)
	switch {
	case errors.Is(err, ErrTronTokenLegOverTheFeeLimit):
		return Plan{Verdict: VerdictFeeAboveCap}, nil
	case errors.Is(err, tronoutbound.ErrTransferRefused):
		return Plan{Verdict: VerdictTokenRefused}, nil
	}
	return plan, nodeError(err)
}

func (f TronFamily) RefusesTheTreasury(ctx context.Context, token Holding) (bool, error) {
	refused, err := RefusesTheTreasury(func(amount *big.Int) ([]byte, error) {
		return tronoutbound.TRC20TransferData(token.Treasury, amount)
	}, func(data []byte) (bool, error) {
		_, err := f.Node.EstimateEnergyAtHead(ctx, token.Treasury, token.Token, data)
		if errors.Is(err, tronoutbound.ErrTransferRefused) {
			return true, nil
		}
		return false, err
	})
	return refused, nodeError(err)
}

// What Solana planning reads, all at the node's head.
type SolanaNode interface {
	SolanaPricingRPC
	LamportBalanceAtHead(ctx context.Context, address string) (*big.Int, error)
	SPLBalanceAtHead(ctx context.Context, owner, mint string) (*big.Int, error)
	// Every token account owner holds of mint, as ingestion credits it.
	SPLBalanceHeld(ctx context.Context, owner, mint string) (*big.Int, error)
}

type SolanaFamily struct {
	Node                 SolanaNode
	Network              ReferenceNetwork
	LamportsPerSignature int64
}

func (f SolanaFamily) Price(ctx context.Context, c Candidate) (Plan, error) {
	h := c.Holding
	lamports := func(ctx context.Context) (*big.Int, error) { return f.Node.LamportBalanceAtHead(ctx, h.Source) }
	if c.Native {
		head, err := ReadHead(ctx, f.Network, f.Node, lamports, c.Confirmed, ErrSolanaPlanningNode, ErrBehindLedger)
		if err != nil {
			return Plan{}, nodeError(err)
		}
		if h.returned() {
			treasury, err := f.Node.Treasury(ctx, h.Treasury)
			if err != nil {
				return Plan{}, nodeError(err)
			}
			h.Retain = solanaReturnRetain(h.Retain, c.Confirmed, head, new(big.Int).SetUint64(treasury.RentExemptLamports))
		}
		h.Ceiling = c.Confirmed
		plan, err := PriceSolanaNative(ctx, f.Node, f.Network, f.LamportsPerSignature, h, wallClock)
		return plan, nodeError(err)
	}
	account := func(ctx context.Context) (*big.Int, error) { return f.Node.SPLBalanceAtHead(ctx, h.Source, h.Token) }
	held := func(ctx context.Context) (*big.Int, error) { return f.Node.SPLBalanceHeld(ctx, h.Source, h.Token) }
	head, _, err := ReadHeadToken(ctx, f.Network, f.Node, account, held, lamports, c.Confirmed, ErrSolanaSPLPlanNode,
		ErrBehindLedger)
	// An account the node read and refused, as under the issuer's freeze, is the wallet's: never a wait on the node.
	if errors.Is(err, solanaoutbound.ErrDestinationAccountUnusable) {
		return Plan{Verdict: VerdictTokenRefused}, nil
	}
	if err != nil {
		return Plan{}, nodeError(err)
	}
	// Only the associated account moves; tokens held in others stay.
	h.Ceiling = Lower(c.Confirmed, head)
	if h.returned() {
		// The rest may be those: the payment goes as far as the associated account holds it.
		h.Ceiling = Lower(c.Confirmed, new(big.Int).Add(head, h.Retain))
	}
	plan, err := PriceSolanaSPL(ctx, f.Node, f.Network, f.LamportsPerSignature, h, wallClock)
	if errors.Is(err, ErrSolanaSPLAmountRange) {
		return Plan{}, err
	}
	return plan, nodeError(err)
}

// The treasury above its rent-exempt minimum cannot pay one more sweep of the asset, its token account's opening
// rent included, beside what the sends in flight hold (the sweep lane's gate, asked once a pass).
func (f SolanaFamily) FeePayerShort(ctx context.Context, db *gorm.DB, h Holding) (bool, error) {
	treasury, err := f.Node.Treasury(ctx, h.Treasury)
	if err != nil {
		return false, nodeError(err)
	}
	rent := int64(0)
	if h.Token != "" {
		rent, err = f.Node.TokenAccountRentLamports(ctx, h.Treasury, h.Token)
		if errors.Is(err, solanaoutbound.ErrDestinationAccountUnusable) {
			return false, fmt.Errorf("%w: %w", ErrTreasuryAccountUnusable, err)
		}
		if err != nil {
			return false, nodeError(err)
		}
	}
	fee, err := SolanaMaximumFeeLamports(SolanaFeeRequirement{
		LamportsPerSignature: f.LamportsPerSignature, AccountRentLamports: rent})
	if err != nil {
		return false, err
	}
	var held string
	if err := db.WithContext(ctx).Raw(`SELECT trunc(`+solanaoutbound.HeldLamports("?")+`)::text`,
		f.Network.BlockchainID).Row().Scan(&held); err != nil {
		return false, fmt.Errorf("read what the Solana fee payer holds: %w", err)
	}
	lamports, ok := new(big.Int).SetString(held, 10)
	if !ok {
		return false, fmt.Errorf("the Solana fee payer holds %q, not lamports", held)
	}
	_, shortfall := FeePayerRoom(new(big.Int).SetUint64(treasury.Lamports),
		new(big.Int).SetUint64(treasury.RentExemptLamports), lamports, fee)
	return shortfall != nil, nil
}

// An XRPL account at the validated ledger, as its node reads it: the balance gross, the reserve's parts observed.
type XRPLAccount struct {
	BalanceDrops, OwnerCount, ReserveBaseDrops, ReserveIncrementDrops int64
	Flags                                                             uint32
}

type XRPLNode interface {
	ReferenceNode
	XRPLAccountAtValidatedLedger(ctx context.Context, address string) (XRPLAccount, error)
}

type XRPLFamily struct {
	Node     XRPLNode
	Network  ReferenceNetwork
	FeeDrops int64
}

func (f XRPLFamily) Price(ctx context.Context, c Candidate) (Plan, error) {
	h := c.Holding
	if err := identifyReference(ctx, f.Network.BlockchainID, f.Network.Reference, f.Node,
		ErrXRPLPlanningNode); err != nil {
		return Plan{}, nodeError(err)
	}
	account, err := f.Node.XRPLAccountAtValidatedLedger(ctx, h.Source)
	if unfunded, behind := XRPLUnfunded(err, c.Confirmed); unfunded {
		if behind != nil {
			return Plan{}, nodeError(fmt.Errorf("%w: %w", ErrBehindLedger, behind))
		}
		return Plan{Verdict: VerdictZeroBalance, Amount: new(big.Int), MaxFee: new(big.Int)}, nil
	}
	if err != nil {
		return Plan{}, nodeError(err)
	}
	// In big integers: a node's wrapped product would read as a small reserve.
	reserve := new(big.Int).Mul(big.NewInt(account.OwnerCount), big.NewInt(account.ReserveIncrementDrops))
	reserve.Add(reserve, big.NewInt(account.ReserveBaseDrops))
	balance := big.NewInt(account.BalanceDrops)
	if account.OwnerCount < 0 || account.ReserveIncrementDrops < 0 || !reserve.IsInt64() {
		return Plan{}, nodeError(ErrXRPLPlanningNode)
	}
	if !HeadCovers(balance, c.Confirmed) {
		return Plan{}, nodeError(ErrBehindLedger)
	}
	if h.returned() {
		// The address's other money covers the reserve as far as it goes: the larger of the two stays, not both.
		h.Retain = new(big.Int).Sub(h.Retain, Lower(h.Retain, reserve))
	}
	h.Retain, err = XRPLRetainDrops(h.Retain, reserve.Int64())
	if err != nil {
		return Plan{}, nodeError(err)
	}
	h.Ceiling = c.Confirmed
	plan, err := PriceXRPLNative(ctx, f.Node, f.Network, f.FeeDrops, h, wallClock)
	// The lane asks the address the shop named, with its tag, before it signs.
	if err != nil || plan.Verdict != VerdictTransfer || h.returned() {
		return plan, nodeError(err)
	}
	treasury, readErr := f.Node.XRPLAccountAtValidatedLedger(ctx, h.Treasury)
	refusal, err := XRPLTreasuryRefusal(treasury.Flags, readErr, plan.Amount.Int64(), account.ReserveBaseDrops)
	if err != nil {
		return Plan{}, nodeError(err)
	}
	if refusal != "" {
		return Plan{Verdict: VerdictTreasuryRefuses}, nil
	}
	return plan, nil
}
