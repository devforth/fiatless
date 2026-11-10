package bitcoin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"fiatless/pkg/httpclient"
)

type TransactionFlow struct {
	Inputs  []TransactionInput  `json:"inputs"`
	Outputs []TransactionOutput `json:"outputs"`
}

type TransactionInput struct {
	Index      int     `json:"index"`
	TxID       string  `json:"txid,omitempty"`
	Vout       *uint32 `json:"vout,omitempty"`
	Address    string  `json:"address,omitempty"`
	ValueSats  *string `json:"value_sats"`
	Coinbase   bool    `json:"coinbase,omitempty"`
	ScriptType string  `json:"script_type,omitempty"`
	ScriptHex  string  `json:"script_hex,omitempty"`
}

type TransactionOutput struct {
	Index      uint32 `json:"index"`
	Address    string `json:"address,omitempty"`
	ValueSats  string `json:"value_sats"`
	ScriptType string `json:"script_type,omitempty"`
	ScriptHex  string `json:"script_hex,omitempty"`
}

type TransactionReader func(context.Context, string, string) (TransactionFlow, error)

type flowTransaction struct {
	rpcTransaction
	BlockHash string `json:"blockhash"`
}

// The block hint avoids needing txindex and never re-picks the inclusion by height after a reorg.
func (c *NodeClient) TransactionFlow(ctx context.Context, txHash, blockHash string) (TransactionFlow, error) {
	txHash, err := normalizeHash("transaction id", txHash)
	if err != nil {
		return TransactionFlow{}, err
	}
	blockHash, err = normalizeHash("inclusion block hash", blockHash)
	if err != nil {
		return TransactionFlow{}, err
	}

	var partial *TransactionFlow
	raw, err := c.Call(ctx, "getrawtransaction", strings.TrimPrefix(txHash, "0x"), 2, strings.TrimPrefix(blockHash, "0x"))
	if err == nil {
		var transaction flowTransaction
		if err := json.Unmarshal(raw, &transaction); err != nil {
			return TransactionFlow{}, fmt.Errorf("decode Bitcoin transaction: %w", err)
		}
		actualBlock, err := normalizeHash("returned block hash", transaction.BlockHash)
		if err != nil || actualBlock != blockHash {
			return TransactionFlow{}, errors.New("Bitcoin transaction returned a different inclusion block")
		}
		flow, err := transactionFlowOf(transaction.rpcTransaction, txHash)
		if err != nil {
			return TransactionFlow{}, err
		}
		if completePrevouts(flow) {
			return flow, nil
		}
		partial = &flow
	}

	// Older nodes lack getrawtransaction verbosity 2; the verbosity-3 block also fills missing prevouts.
	// Read a transaction at a time: only the one asked for is kept.
	var returnedHash string
	var found *rpcTransaction
	err = c.StreamBlock(ctx, strings.TrimPrefix(blockHash, "0x"), func(stream *httpclient.JSONStream) error {
		return stream.Fields(func(key string) error {
			switch key {
			case "hash":
				return stream.Decode(&returnedHash)
			case "tx":
				return stream.Array(func() error {
					transaction, err := readTransaction(stream, true)
					if err == nil && found == nil &&
						strings.TrimPrefix(strings.ToLower(transaction.TxID), "0x") == strings.TrimPrefix(txHash, "0x") {
						found = &transaction
					}
					return err
				})
			}
			return stream.Skip()
		})
	})
	if err != nil {
		if partial != nil {
			return *partial, nil
		}
		return TransactionFlow{}, err
	}
	actualBlock, err := normalizeHash("returned block hash", returnedHash)
	if err != nil || actualBlock != blockHash {
		return TransactionFlow{}, errors.New("Bitcoin node returned a different inclusion block")
	}
	if found == nil {
		return TransactionFlow{}, errors.New("Bitcoin transaction is absent from its inclusion block")
	}
	return transactionFlowOf(*found, txHash)
}

func completePrevouts(flow TransactionFlow) bool {
	for _, input := range flow.Inputs {
		if !input.Coinbase && input.ValueSats == nil {
			return false
		}
	}
	return true
}

func transactionFlowOf(transaction rpcTransaction, expectedHash string) (TransactionFlow, error) {
	actualHash, err := normalizeHash("returned transaction id", transaction.TxID)
	if err != nil || actualHash != expectedHash {
		return TransactionFlow{}, errors.New("Bitcoin node returned a different transaction")
	}
	if len(transaction.Vin) == 0 || len(transaction.Vout) == 0 {
		return TransactionFlow{}, errors.New("Bitcoin transaction has incomplete inputs or outputs")
	}
	flow := TransactionFlow{
		Inputs:  make([]TransactionInput, 0, len(transaction.Vin)),
		Outputs: make([]TransactionOutput, 0, len(transaction.Vout)),
	}
	for index, vin := range transaction.Vin {
		input := TransactionInput{Index: index, Coinbase: vin.Coinbase != ""}
		if input.Coinbase {
			if len(transaction.Vin) != 1 || vin.TxID != "" || vin.Vout != nil {
				return TransactionFlow{}, errors.New("Bitcoin coinbase input has an invalid shape")
			}
		} else {
			prevHash, err := normalizeHash("previous transaction id", vin.TxID)
			if err != nil || vin.Vout == nil {
				return TransactionFlow{}, errors.New("Bitcoin input has no valid previous outpoint")
			}
			input.TxID, input.Vout = strings.TrimPrefix(prevHash, "0x"), vin.Vout
			if vin.Prevout != nil {
				input.Address = vin.Prevout.ScriptPubKey.Address
				input.ScriptType = vin.Prevout.ScriptPubKey.Type
				input.ScriptHex = vin.Prevout.ScriptPubKey.Hex
				if vin.Prevout.Value != nil {
					sats, err := satoshisOf(*vin.Prevout.Value)
					if err != nil {
						return TransactionFlow{}, err
					}
					value := strconv.FormatInt(sats, 10)
					input.ValueSats = &value
				}
			}
		}
		flow.Inputs = append(flow.Inputs, input)
	}
	for index, vout := range transaction.Vout {
		if vout.N == nil || uint64(*vout.N) != uint64(index) || vout.Value == nil {
			return TransactionFlow{}, errors.New("Bitcoin output has no valid index or value")
		}
		sats, err := satoshisOf(*vout.Value)
		if err != nil {
			return TransactionFlow{}, err
		}
		flow.Outputs = append(flow.Outputs, TransactionOutput{
			Index: *vout.N, ValueSats: strconv.FormatInt(sats, 10),
			Address: vout.ScriptPubKey.Address, ScriptType: vout.ScriptPubKey.Type, ScriptHex: vout.ScriptPubKey.Hex,
		})
	}
	return flow, nil
}
