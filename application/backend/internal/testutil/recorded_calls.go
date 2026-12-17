package testutil

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
)

// TronSimulation is a TriggerConstantContract call mainnet java-tron answered through TronGrid.
type TronSimulation struct {
	Owner, Contract string
	Data            []byte
	Answer          *api.TransactionExtention
}

type tronGridCall struct {
	OwnerAddress     string `json:"owner_address"`
	ContractAddress  string `json:"contract_address"`
	FunctionSelector string `json:"function_selector"`
	Parameter        string `json:"parameter"`
	Data             string `json:"data"`
}

type tronGridAnswer struct {
	ConstantResult []string `json:"constant_result"`
	Result         struct {
		Result  bool   `json:"result"`
		Message string `json:"message"`
	} `json:"result"`
	EnergyUsed    int64 `json:"energy_used"`
	EnergyPenalty int64 `json:"energy_penalty"`
	Logs          []struct {
		Address string   `json:"address"`
		Topics  []string `json:"topics"`
		Data    string   `json:"data"`
	} `json:"logs"`
	Transaction *struct {
		Ret []struct {
			Ret string `json:"ret"`
		} `json:"ret"`
		RawData struct {
			Contract []struct {
				Parameter struct {
					Value tronGridCall `json:"value"`
				} `json:"parameter"`
			} `json:"contract"`
		} `json:"raw_data"`
	} `json:"transaction"`
}

// RecordedTronSimulation turns TronGrid's visible JSON ({request, answer}, or an answer naming its call) into gRPC.
func RecordedTronSimulation(t *testing.T, name string) TronSimulation {
	t.Helper()
	raw := readRecorded(t, "tron", name)
	var doc struct {
		Request *tronGridCall  `json:"request"`
		Answer  tronGridAnswer `json:"answer"`
	}
	decodeRecorded(t, name, raw, &doc)
	call := doc.Request
	if call == nil {
		decodeRecorded(t, name, raw, &doc.Answer)
		if doc.Answer.Transaction == nil || len(doc.Answer.Transaction.RawData.Contract) != 1 {
			t.Fatalf("%s names no call", name)
		}
		call = &doc.Answer.Transaction.RawData.Contract[0].Parameter.Value
	}
	data := recordedHex(t, call.Data)
	if call.FunctionSelector != "" {
		data = append(crypto.Keccak256([]byte(call.FunctionSelector))[:4], recordedHex(t, call.Parameter)...)
	}

	recorded := doc.Answer
	answer := &api.TransactionExtention{
		Result:     &api.Return{Result: recorded.Result.Result, Message: []byte(recorded.Result.Message)},
		EnergyUsed: recorded.EnergyUsed, EnergyPenalty: recorded.EnergyPenalty,
	}
	for _, word := range recorded.ConstantResult {
		answer.ConstantResult = append(answer.ConstantResult, recordedHex(t, word))
	}
	for _, log := range recorded.Logs {
		// The visible JSON spells the log's bare 20-byte address in base58check.
		payload, version, err := base58.CheckDecode(log.Address)
		if err != nil {
			t.Fatalf("%s: log address %q: %v", name, log.Address, err)
		}
		entry := &core.TransactionInfo_Log{Address: append([]byte{version}, payload...), Data: recordedHex(t, log.Data)}
		for _, topic := range log.Topics {
			entry.Topics = append(entry.Topics, recordedHex(t, topic))
		}
		answer.Logs = append(answer.Logs, entry)
	}
	if recorded.Transaction != nil {
		answer.Transaction = &core.Transaction{}
		for _, ret := range recorded.Transaction.Ret {
			answer.Transaction.Ret = append(answer.Transaction.Ret, &core.Transaction_Result{
				Ret: core.Transaction_ResultCode(core.Transaction_ResultCode_value[ret.Ret]),
			})
		}
	}
	return TronSimulation{Owner: call.OwnerAddress, Contract: call.ContractAddress, Data: data, Answer: answer}
}

// RecordedEthCallOutput loads testdata/evm/<name>, an eth_call and a mainnet node's answer, and returns its output.
func RecordedEthCallOutput(t *testing.T, name string) []byte {
	t.Helper()
	var doc struct {
		Answer struct {
			Result *hexutil.Bytes `json:"result"`
		} `json:"answer"`
	}
	decodeRecorded(t, name, readRecorded(t, "evm", name), &doc)
	if doc.Answer.Result == nil {
		t.Fatalf("%s holds no answered call", name)
	}
	return *doc.Answer.Result
}

// RecordedRPCError is a JSON-RPC error a mainnet node answered, with the methods geth's client gives its own.
type RecordedRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e RecordedRPCError) Error() string  { return e.Message }
func (e RecordedRPCError) ErrorCode() int { return e.Code }
func (e RecordedRPCError) ErrorData() any { return e.Data }

// RecordedEthCallError loads testdata/evm/<name>, a call and a mainnet node's refusal, and returns the refusal.
func RecordedEthCallError(t *testing.T, name string) RecordedRPCError {
	t.Helper()
	var doc struct {
		Answer struct {
			Error *RecordedRPCError `json:"error"`
		} `json:"answer"`
	}
	decodeRecorded(t, name, readRecorded(t, "evm", name), &doc)
	if doc.Answer.Error == nil || doc.Answer.Error.Message == "" {
		t.Fatalf("%s holds no refused call", name)
	}
	return *doc.Answer.Error
}

func readRecorded(t *testing.T, family, name string) []byte {
	t.Helper()
	dir, err := backendDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "internal", "testutil", "testdata", family, name))
	if err != nil {
		t.Fatalf("read the recorded answer: %v", err)
	}
	return raw
}

func decodeRecorded(t *testing.T, name string, raw []byte, into any) {
	t.Helper()
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
}

func recordedHex(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(value)
	if err != nil {
		t.Fatalf("recorded hex %q: %v", value, err)
	}
	return decoded
}
