package sweeps

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Failures that sent nothing: the held payment stays on its way, planned again after the quiet period. After any other
// the shop is asked again, never the chain.
var plannedAgain = []string{"sweep_stale", "gas_top_up_failed", outbound.SweepNotAdmittedCode, "insufficient_balance"}

// Ends the held payments whose send to the shop's address settled: paid, or waiting for a new answer. A send that failed
// before the answer belongs to an earlier one.
func (p *Planner) followReturns(ctx context.Context, networkID uuid.UUID) error {
	var settled []struct {
		HoldID     uuid.UUID `gorm:"column:hold_id"`
		AnsweredAt time.Time `gorm:"column:answered_at"`
		Paid       bool      `gorm:"column:paid"`
		Code       string    `gorm:"column:code"`
	}
	if err := p.db.WithContext(ctx).Raw(`
		SELECT hold.id AS hold_id, hold.answered_at, sent.status = 'confirmed' AS paid, COALESCE(sent.failure_code, '') AS code
		  FROM payment_holds AS hold
		 CROSS JOIN LATERAL (
		       SELECT newest.status, newest.failure_code, newest.completed_at FROM withdrawals AS newest
		        WHERE newest.payment_hold_id = hold.id ORDER BY newest.created_at DESC LIMIT 1) AS sent
		 WHERE hold.blockchain_id = ? AND hold.status = 'sending' AND `+sqlfrag.NoRecoveryHold+`
		   AND (sent.status = 'confirmed' OR sent.status = 'failed' AND sent.completed_at >= hold.answered_at
		        AND COALESCE(sent.failure_code, '') NOT IN ?)`, networkID, plannedAgain).Scan(&settled).Error; err != nil {
		return fmt.Errorf("follow the held payments sent to an address: %w", err)
	}
	var failed []error
	for _, send := range settled {
		if send.Paid {
			failed = append(failed, p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				return outbound.EndReturn(tx, send.HoldID)
			}))
			continue
		}
		failed = append(failed, p.askAgain(ctx, networkID, send.HoldID, send.AnsweredAt, send.Code))
	}
	return errors.Join(failed...)
}

func (p *Planner) askAgain(ctx context.Context, networkID, hold uuid.UUID, answered time.Time, reason string) error {
	var asked bool
	err := p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) (err error) {
		asked, err = outbound.AskAgain(tx, hold, answered, reason)
		return err
	})
	if err == nil && asked {
		applog.L().Warn("a held payment did not reach the address the shop named: it waits for a new answer",
			"network_id", networkID, "held_payment_id", hold, "reason", reason)
	}
	return err
}

// A held payment the shop sent to an address, with its address's whole confirmed balance of the coin.
type requestedReturn struct {
	HoldID          uuid.UUID `gorm:"column:hold_id"`
	AssetID         uuid.UUID `gorm:"column:chain_asset_id"`
	Decimals        int       `gorm:"column:decimals"`
	Token           string    `gorm:"column:token"`
	DepositWalletID uuid.UUID `gorm:"column:deposit_wallet_id"`
	Address         string    `gorm:"column:address"`
	Amount          string    `gorm:"column:amount"`
	Destination     string    `gorm:"column:destination_address"`
	Tag             *int64    `gorm:"column:destination_tag"`
	AnsweredAt      time.Time `gorm:"column:answered_at"`
	MoneyLeft       bool      `gorm:"column:money_left"`
	BroughtLess     bool      `gorm:"column:brought_less"`
	Confirmed       *string   `gorm:"column:confirmed"`
	Late            bool      `gorm:"column:late"`
	Coin            *string   `gorm:"column:coin"`
	HeldCoin        string    `gorm:"column:held_coin"`
}

// Queues the held payments the shop sent to an address, whatever the network's auto sweep, interval and policies say.
// The coin goes before the tokens: a token's send pays its gas from the address. The budget is read, and returned, only
// where one waits.
func (p *Planner) planReturns(ctx context.Context, network plannedNetwork, block plannedBlock) (*passBudget, error) {
	query, args := p.returnsQuery(network, block)
	var requested []requestedReturn
	if err := p.db.WithContext(ctx).Raw(query, args).Scan(&requested).Error; err != nil {
		return nil, fmt.Errorf("read the held payments to send: %w", err)
	}
	if len(requested) == 0 {
		return nil, nil
	}
	budget, err := p.budget(ctx, network.ID)
	if err != nil {
		return nil, err
	}
	var failed []error
	for _, held := range requested {
		if err := p.planReturn(ctx, network, block, held, budget); err != nil {
			failed = append(failed, fmt.Errorf("send held payment %s: %w", held.HoldID, err))
		}
	}
	return budget, errors.Join(failed...)
}

func (p *Planner) returnsQuery(network plannedNetwork, block plannedBlock) (string, map[string]any) {
	return `
		WITH ready AS MATERIALIZED (
		    SELECT requested.id AS hold_id, requested.chain_asset_id, requested.amount::text AS amount,
		           requested.destination_address, requested.destination_tag, requested.answered_at,
		           deposit.id AS deposit_wallet_id, deposit.wallet_id, deposit.address, asset.decimals,
		           asset.standard = 'native' AS native,
		           COALESCE(asset.identity ->> 'contract_address', asset.identity ->> 'mint', '') AS token,
		           ` + sqlfrag.MoneyLeft("requested") + ` AS money_left,
		           ` + sqlfrag.HeldCredit("requested") + ` < requested.amount AS brought_less
		      FROM payment_holds AS requested
		     CROSS JOIN LATERAL (SELECT * FROM deposit_wallets WHERE id = requested.deposit_wallet_id OFFSET 0) AS deposit
		     CROSS JOIN LATERAL (SELECT state FROM chain_transactions WHERE id = requested.chain_transaction_id
		                         OFFSET 0) AS payment
		      JOIN chain_assets AS asset ON asset.id = requested.chain_asset_id AND asset.state = 'active'
		       AND asset.decimals IS NOT NULL
		     WHERE requested.blockchain_id = @network AND requested.status = 'sending' AND payment.state = 'confirmed'
		       AND ` + sqlfrag.NoRecoveryHold + ` AND NOT ` + sqlfrag.AnotherPaymentWaits("deposit.id") + `
		       AND NOT ` + addressInFlight + ` AND NOT ` + failedSweepHold + `
		)
		SELECT ready.*, money.confirmed::text AS confirmed, money.late,
		       (SELECT trim_scale(COALESCE(sum(held.amount * (
		               SELECT power(10::numeric, coin.decimals) FROM chain_assets AS coin
		                WHERE coin.id = held.chain_asset_id AND coin.standard = 'native')), 0))::text
		          FROM ` + sqlfrag.OpenHolds("ready.deposit_wallet_id") + `) AS held_coin` +
		network.confirmedCoin("ready", "NOT ready.native") + `
		  FROM ready
		 CROSS JOIN LATERAL (` + sqlfrag.ConfirmedMoney("ready", "ready.chain_asset_id", "ready.native", "@position",
		network.profile.AddressExpression) + `) AS money
		 ORDER BY NOT ready.native, ready.answered_at, ready.hold_id`, map[string]any{
		"network": network.ID, "position": block.Position, "quiet": interval(p.quiet),
	}
}

// Prices one held payment and queues its send, or asks the shop again where no later pass could send it.
func (p *Planner) planReturn(
	ctx context.Context, network plannedNetwork, block plannedBlock, held requestedReturn, budget *passBudget,
) error {
	switch {
	case held.MoneyLeft:
		return p.askAgain(ctx, network.ID, held.HoldID, held.AnsweredAt, outbound.ReasonMoneyLeft)
	case held.BroughtLess:
		return p.askAgain(ctx, network.ID, held.HoldID, held.AnsweredAt, outbound.ReasonBroughtLess)
	}
	plan, err := p.priceReturn(ctx, network, block, held)
	var node *NodeError
	switch {
	case errors.Is(err, ErrNetworkFeeOverLimit):
		applog.L().Warn("a held payment's send waits for the network's fee to fall; the next pass sends it", "network_id",
			network.ID, "held_payment_id", held.HoldID, "error", err)
		return nil
	case errors.As(err, &node):
		applog.L().Warn("a held payment's send waits for the node; the next pass sends it", "network_id", network.ID,
			"held_payment_id", held.HoldID, "error", err)
		return nil
	case quarantine.Transient(err):
		return err
	case err != nil:
		return p.askAgain(ctx, network.ID, held.HoldID, held.AnsweredAt, planningCode(err))
	}
	switch plan.Verdict {
	case VerdictTransfer:
		return p.writeReturn(ctx, network, held, plan, budget)
	case VerdictFeeAboveCap, VerdictFeePayerShort:
		applog.L().Info("a held payment's send waits: its fee cannot be paid now", "network_id", network.ID,
			"held_payment_id", held.HoldID, "reason", plan.Verdict)
		return nil
	case VerdictZeroBalance, VerdictBelowThreshold:
		// A credit is still to be posted: the balance says nothing yet.
		if held.Late {
			return nil
		}
		if plan.Verdict == VerdictZeroBalance {
			return p.askAgain(ctx, network.ID, held.HoldID, held.AnsweredAt, outbound.ReasonMoneyLeft)
		}
		return p.askAgain(ctx, network.ID, held.HoldID, held.AnsweredAt, outbound.ReasonAmountBelowFee)
	}
	return p.askAgain(ctx, network.ID, held.HoldID, held.AnsweredAt, string(plan.Verdict))
}

// All of the address's confirmed balance but what is not this payment's: the family takes a coin's fee out of the rest.
func (p *Planner) priceReturn(
	ctx context.Context, network plannedNetwork, block plannedBlock, held requestedReturn,
) (Plan, error) {
	confirmed, err := confirmedAtomic(held.Confirmed, held.Decimals)
	if err != nil {
		return Plan{}, err
	}
	amount, err := confirmedAtomic(&held.Amount, held.Decimals)
	if err != nil {
		return Plan{}, err
	}
	retain := new(big.Int).Sub(confirmed, amount)
	if retain.Sign() < 0 {
		retain.SetInt64(0)
	}
	heldCoin, parsed := new(big.Int).SetString(held.HeldCoin, 10)
	if !parsed {
		return Plan{}, fmt.Errorf("the address holds %q of the coin for its payments, not an atomic amount", held.HeldCoin)
	}
	coin, err := network.coinAtomic(held.Coin)
	if err != nil {
		return Plan{}, err
	}
	return p.families[network.ID].Price(ctx, Candidate{
		Source: held.Address, Treasury: network.Treasury, Destination: held.Destination,
		BlockHash: block.Hash, BlockPosition: block.Position, Minimum: new(big.Int), Retain: retain,
		Token: held.Token, TokenDecimals: held.Decimals,
		Confirmed: confirmed, Native: held.Token == "", Coin: coin, HeldCoin: heldCoin,
	})
}

// Under the hold's row, held to the commit: the rows the send needs, if the answer is the one priced and the send may go
// with its row in place. Else nothing, and a later pass looks again.
func (p *Planner) writeReturn(
	ctx context.Context, network plannedNetwork, held requestedReturn, plan Plan, budget *passBudget,
) error {
	need, topUp, fits := budget.fits(plan)
	if !fits {
		applog.L().Info("a held payment's send waits for native funds or an earlier gas top-up", "network_id", network.ID,
			"held_payment_id", held.HoldID)
		return nil
	}
	err := p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		answered := tx.Exec(`
			SELECT 1 FROM payment_holds
			 WHERE id = ? AND status = 'sending' AND destination_address = ? AND destination_tag IS NOT DISTINCT FROM ?
			   AND amount = CAST(? AS numeric)
			   FOR UPDATE`, held.HoldID, held.Destination, held.Tag, held.Amount)
		if answered.Error != nil {
			return fmt.Errorf("hold the answer: %w", answered.Error)
		}
		if answered.RowsAffected != 1 {
			return errAnswerMoved
		}
		ids, err := p.queue(tx, network, plannedAsset{ID: held.AssetID, Decimals: held.Decimals},
			enrolled{DepositWalletID: held.DepositWalletID, Address: held.Address}, plan,
			receiver{address: held.Destination, tag: held.Tag, hold: &held.HoldID})
		if err != nil {
			return err
		}
		var may bool
		if err := tx.Raw(`SELECT `+sqlfrag.ReturnMayGo("withdrawal")+` FROM withdrawals AS withdrawal WHERE withdrawal.id = ?`,
			ids[len(ids)-1]).Row().Scan(&may); err != nil {
			return fmt.Errorf("ask whether the held payment may go: %w", err)
		}
		if !may {
			return errAnswerMoved
		}
		return nil
	})
	if errors.Is(err, errAnswerMoved) || errors.Is(err, errInFlight) {
		return nil
	}
	if err != nil {
		return err
	}
	budget.spend(need, topUp)
	return nil
}

var errAnswerMoved = errors.New("the held payment changed while its send was priced")
