package bitcoin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// TransactionFlow is the node's complete vin/vout, including entries that do
// not create ledger effects (coinbase, zero values and scripts without an address).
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

// TransactionFlow reads only an already indexed transaction in its persisted
// inclusion block. A block hint avoids requiring txindex or choosing a new
// inclusion by height after a reorg. No node response is returned verbatim.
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

	// Older nodes may support the scanner's verbosity-3 block read but not
	// getrawtransaction verbosity 2. It can also supply missing undo data.
	raw, err = c.Block(ctx, strings.TrimPrefix(blockHash, "0x"), blockVerbosity)
	if err != nil {
		if partial != nil {
			return *partial, nil
		}
		return TransactionFlow{}, err
	}
	var block struct {
		Hash string           `json:"hash"`
		Tx   []rpcTransaction `json:"tx"`
	}
	if err := json.Unmarshal(raw, &block); err != nil {
		return TransactionFlow{}, fmt.Errorf("decode Bitcoin transaction block: %w", err)
	}
	actualBlock, err := normalizeHash("returned block hash", block.Hash)
	if err != nil || actualBlock != blockHash {
		return TransactionFlow{}, errors.New("Bitcoin node returned a different inclusion block")
	}
	for _, transaction := range block.Tx {
		if strings.TrimPrefix(strings.ToLower(transaction.TxID), "0x") == strings.TrimPrefix(txHash, "0x") {
			return transactionFlowOf(transaction, txHash)
		}
	}
	return TransactionFlow{}, errors.New("Bitcoin transaction is absent from its inclusion block")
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
