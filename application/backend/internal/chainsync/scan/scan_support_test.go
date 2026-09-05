package scan

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
)

// testStream is the EVM canonical stream, not an invented one, because the
// withdrawal spend gate (migration 15) is still keyed to that exact name. Tests
// here assert that a reorg rewind makes balances unspendable, which only holds
// while the checkpoint they write is the one the gate recognises.
//
// That coupling is the gate's current scoping mechanism rather than a defect:
// only EVM has a canonical runtime today. It does mean the gate must learn the
// second chain's stream before that chain's withdrawals can be admitted.
const testStream = "live:evm:canonical:v1"

// testObservation is a deliberately minimal stand-in for a chain's node record.
// These tests exercise the lease, the cursor, reorg rewind and the checkpoint
// advance — none of which may depend on what a particular chain's transaction
// looks like. Using a made-up observation here is the point: if the machinery
// ever needs a chain-specific field, this file stops compiling.
type testObservation struct {
	TxHash           string
	BlockHash        string
	BlockNumber      uint64
	TransactionIndex uint64
	From             string
	To               *string
	ValueAtomic      string
	FeeAtomic        string
	Input            string
	Succeeded        bool
	// Logs are token transfers: parties named only here, never in the
	// envelope, which is how a token deposit reaches a wallet.
	Logs []testLogTransfer
}

type testLogTransfer struct {
	From        string
	To          string
	ValueAtomic string
}

// nativeTestDecoder produces the same two-event shape every real decoder does:
// a native transfer (debit sender, credit recipient) and a separate fee event
// debiting the payer.
type nativeTestDecoder struct {
	assetID  uuid.UUID
	decimals uint32
}

func newNativeTestDecoder(assetID uuid.UUID) (*nativeTestDecoder, error) {
	if assetID == uuid.Nil {
		return nil, errors.New("test decoder requires a chain asset")
	}
	return &nativeTestDecoder{assetID: assetID, decimals: 18}, nil
}

func (d *nativeTestDecoder) Decode(observation testObservation) (DecodedTransaction, error) {
	txHash := strings.TrimSpace(observation.TxHash)
	if txHash == "" {
		return DecodedTransaction{}, errors.New("test observation has no transaction hash")
	}
	decoded := DecodedTransaction{
		TxHash: txHash, BlockHash: observation.BlockHash,
		BlockNumber: observation.BlockNumber, TransactionIndex: observation.TransactionIndex,
		SenderAddress: observation.From, RecipientAddress: observation.To,
		Succeeded: observation.Succeeded,
	}

	if observation.Succeeded && observation.To != nil {
		value, raw, err := d.amount(observation.ValueAtomic)
		if err != nil {
			return DecodedTransaction{}, err
		}
		if !value.IsZero() {
			// RawAmount is the signed canonical atomic integer; Amount is its
			// display value. The canonical writer rejects any disagreement.
			decoded.Events = append(decoded.Events, Event{
				EventKey: "test:" + txHash + ":native:root", TxID: txHash,
				EventKind: "test_native_transfer",
				Effects: []Effect{
					{
						EffectKey: "from:" + observation.From, EffectIndex: 0,
						ChainAssetID: d.assetID, Address: observation.From,
						Amount: value.Neg(), RawAmount: "-" + raw,
						Kind: models.ChainEffectKindBalanceDelta,
					},
					{
						EffectKey: "to:" + *observation.To, EffectIndex: 1,
						ChainAssetID: d.assetID, Address: *observation.To,
						Amount: value, RawAmount: raw,
						Kind: models.ChainEffectKindBalanceDelta,
					},
				},
			})
		}
	}

	for index, log := range observation.Logs {
		value, raw, err := d.amount(log.ValueAtomic)
		if err != nil || !observation.Succeeded {
			return DecodedTransaction{}, err
		}
		key := fmt.Sprintf("test:%s:token:%d", txHash, index)
		decoded.Events = append(decoded.Events, Event{
			EventKey: key, TxID: txHash, EventKind: "test_token_transfer",
			Effects: []Effect{
				{
					EffectKey: "from:" + log.From, EffectIndex: 0,
					ChainAssetID: d.assetID, Address: log.From,
					Amount: value.Neg(), RawAmount: "-" + raw,
					Kind: models.ChainEffectKindBalanceDelta,
				},
				{
					EffectKey: "to:" + log.To, EffectIndex: 1,
					ChainAssetID: d.assetID, Address: log.To,
					Amount: value, RawAmount: raw,
					Kind: models.ChainEffectKindBalanceDelta,
				},
			},
		})
	}

	fee, rawFee, err := d.amount(observation.FeeAtomic)
	if err != nil {
		return DecodedTransaction{}, err
	}
	if !fee.IsZero() {
		decoded.Fee = &fee
		decoded.RawFee = &rawFee
		decoded.Events = append(decoded.Events, Event{
			EventKey: "test:" + txHash + ":fee", TxID: txHash,
			EventKind: "test_transaction_fee",
			Effects: []Effect{{
				EffectKey: "payer:" + observation.From, EffectIndex: 0,
				ChainAssetID: d.assetID, Address: observation.From,
				Amount: fee.Neg(), RawAmount: "-" + rawFee,
				Kind: models.ChainEffectKindFee,
			}},
		})
	}
	return decoded, nil
}

func (d *nativeTestDecoder) amount(atomic string) (ledger.ExactAmount, string, error) {
	atomic = strings.TrimSpace(atomic)
	if atomic == "" {
		atomic = "0"
	}
	units, ok := new(big.Int).SetString(atomic, 10)
	if !ok {
		return ledger.ExactAmount{}, "", fmt.Errorf("unparsable test atomic amount %q", atomic)
	}
	amount, err := ledger.ExactAmountFromAtomic(units, d.decimals)
	if err != nil {
		return ledger.ExactAmount{}, "", err
	}
	return amount, units.String(), nil
}
