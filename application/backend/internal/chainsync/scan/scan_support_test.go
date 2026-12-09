package scan

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
)

// Must match the spend gate's ^live:[a-z0-9-]+:canonical:v1$, or the reorg tests prove nothing.
const testStream = "live:evm:canonical:v1"

// Deliberately chain-agnostic: if the scanner needs a chain-specific field, this stops compiling.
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
	// Token transfers: parties named only here, never in the envelope.
	Logs []testLogTransfer
}

type testLogTransfer struct {
	From        string
	To          string
	ValueAtomic string
}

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
