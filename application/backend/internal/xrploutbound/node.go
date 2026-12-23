// Package xrploutbound signs XRPL withdrawals; an unanswered send parks until Recover resolves it.
package xrploutbound

import (
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// Every command this lane sends is answered in kilobytes: one account, one peer's lines, one transaction.
const maxResponseBytes = 4 << 20

// rippled's actNotFound: for the treasury, an account never funded, which holds no XRP at all.
var ErrAccountNotFound = errors.New("XRPL account does not exist")

type SendOutcome = outbound.SendOutcome

const (
	SendAccepted  = outbound.SendAccepted
	SendRejected  = outbound.SendRejected
	SendAmbiguous = outbound.SendAmbiguous
)

// Raw JSON-RPC: the xrpl-go client ignores cancellation and sleeps between retries.
type NodeRPC struct {
	url    string
	client *http.Client
}

func NewNodeRPC(url string, client *http.Client) (*NodeRPC, error) {
	if strings.TrimSpace(url) == "" {
		return nil, errors.New("XRPL outbound node requires a JSON-RPC URL")
	}
	if client == nil {
		// No default client: an unlimited sender gets banned by a shared public node.
		return nil, errors.New("XRPL outbound node requires an HTTP client")
	}
	return &NodeRPC{url: strings.TrimRight(url, "/"), client: client}, nil
}

// Read in one account_info call so no two fields describe different moments.
type AccountState struct {
	// Sequence is the next sequence number this account will accept.
	Sequence        uint32
	ValidatedLedger uint32
	// Reserve inputs: an account may only spend down to base + owner_count * increment.
	BalanceDrops int64
	OwnerCount   int64
	// The AccountRoot's lsf flags, such as whether a payment to it needs a tag or a preauthorization.
	Flags uint32
}

func (n *NodeRPC) AccountState(ctx context.Context, address string) (AccountState, error) {
	var reply struct {
		Result struct {
			AccountData struct {
				Sequence uint32 `json:"Sequence"`
				// Drops, as a string on the wire.
				Balance    string `json:"Balance"`
				OwnerCount int64  `json:"OwnerCount"`
				Flags      uint32 `json:"Flags"`
			} `json:"account_data"`
			LedgerCurrentIndex uint32 `json:"ledger_current_index"`
			LedgerIndex        uint32 `json:"ledger_index"`
			Validated          bool   `json:"validated"`
		} `json:"result"`
	}
	// The current ledger is still open; read the validated one.
	if err := n.call(ctx, "account_info", map[string]any{
		"account": address, "ledger_index": "validated",
	}, &reply); err != nil {
		return AccountState{}, err
	}
	if !reply.Result.Validated {
		return AccountState{}, errors.New(
			"XRPL account_info did not answer from a validated ledger")
	}
	if reply.Result.AccountData.Sequence == 0 {
		return AccountState{}, fmt.Errorf(
			"XRPL account %s has no sequence; it may be unfunded", address)
	}
	ledger := reply.Result.LedgerIndex
	if ledger == 0 {
		ledger = reply.Result.LedgerCurrentIndex
	}
	if ledger == 0 {
		return AccountState{}, errors.New("XRPL account_info reported no ledger index")
	}
	balance, err := strconv.ParseInt(strings.TrimSpace(reply.Result.AccountData.Balance), 10, 64)
	if err != nil || balance < 0 {
		// Never default to zero: it would look exactly like an empty treasury.
		return AccountState{}, fmt.Errorf(
			"XRPL account %s reported an unreadable balance %q",
			address, reply.Result.AccountData.Balance)
	}
	if reply.Result.AccountData.OwnerCount < 0 {
		return AccountState{}, fmt.Errorf(
			"XRPL account %s reported a negative owner count", address)
	}
	return AccountState{
		Sequence: reply.Result.AccountData.Sequence, ValidatedLedger: ledger,
		BalanceDrops: balance, OwnerCount: reply.Result.AccountData.OwnerCount,
		Flags: reply.Result.AccountData.Flags,
	}, nil
}

// The newest validated ledger's index; the result spells it as a number, the ledger object as a string.
func (n *NodeRPC) ValidatedLedger(ctx context.Context) (uint32, error) {
	var reply struct {
		Result struct {
			LedgerIndex json.RawMessage `json:"ledger_index"`
			Validated   bool            `json:"validated"`
		} `json:"result"`
	}
	if err := n.call(ctx, "ledger", map[string]any{"ledger_index": "validated"}, &reply); err != nil {
		return 0, err
	}
	index, err := strconv.ParseUint(strings.Trim(string(reply.Result.LedgerIndex), `"`), 10, 32)
	if !reply.Result.Validated || err != nil || index == 0 {
		return 0, fmt.Errorf("XRPL ledger named no validated ledger index: %s", reply.Result.LedgerIndex)
	}
	return uint32(index), nil
}

// Amendable, so read from the node rather than hardcoded.
type NetworkReserve struct {
	BaseDrops      int64
	IncrementDrops int64
	// What a payment must pay to be applied now: the base fee times the load the node enforces, fee escalation
	// included; 0 when the node reports no load.
	FeeFloorDrops uint64
}

// server_state, not server_info: it reports drops as integers, not XRP as a float.
func (n *NodeRPC) NetworkReserve(ctx context.Context) (NetworkReserve, error) {
	var reply struct {
		Result struct {
			State struct {
				LoadBase        uint64 `json:"load_base"`
				LoadFactor      uint64 `json:"load_factor"`
				ValidatedLedger struct {
					BaseFee          uint64 `json:"base_fee"`
					ReserveBase      int64  `json:"reserve_base"`
					ReserveIncrement int64  `json:"reserve_inc"`
				} `json:"validated_ledger"`
			} `json:"state"`
		} `json:"result"`
	}
	if err := n.call(ctx, "server_state", map[string]any{}, &reply); err != nil {
		return NetworkReserve{}, err
	}
	state := reply.Result.State
	ledger := state.ValidatedLedger
	if ledger.ReserveBase <= 0 || ledger.ReserveIncrement <= 0 {
		return NetworkReserve{}, errors.New(
			"XRPL server_state reported no validated-ledger reserve parameters")
	}
	return NetworkReserve{
		BaseDrops: ledger.ReserveBase, IncrementDrops: ledger.ReserveIncrement,
		FeeFloorDrops: feeFloorDrops(ledger.BaseFee, state.LoadFactor, state.LoadBase),
	}, nil
}

// Rounded up, and saturated: a load too large to scale is a floor no fee meets.
func feeFloorDrops(baseFee, loadFactor, loadBase uint64) uint64 {
	switch {
	case baseFee == 0 || loadFactor == 0 || loadBase == 0:
		return 0
	case loadFactor > math.MaxUint64/baseFee:
		return math.MaxUint64
	}
	scaled := baseFee * loadFactor
	return scaled/loadBase + min(scaled%loadBase, 1)
}

type TrustLine struct {
	// Present distinguishes "no such line" from a line with a zero limit.
	Present bool
	// Balance and Limit are exact decimal strings, never parsed into a float.
	Balance string
	Limit   string
	// Frozen is this account's own freeze; PeerFrozen is the issuer's.
	Frozen     bool
	PeerFrozen bool
	// Authorized matters only on an issuer that sets RequireAuth.
	Authorized     bool
	ObservedLedger uint32
	// The issuer's AccountRoot at the same ledger; 0 and 1000000000 are no transfer fee.
	IssuerGlobalFreeze bool
	IssuerTransferRate uint32
	// The issuer's NoRipple on this line; set on both lines of a payment, the payment cannot ripple through it.
	IssuerNoRipple bool
}

const lsfGlobalFreeze = 0x00400000

// Scoped by peer: by currency alone, another issuer's same-named currency would match.
// rippled counts every owner-directory entry against a page, peer or not, so the marker is followed to the end.
func (n *NodeRPC) TrustLine(
	ctx context.Context, address, currency, issuer string,
) (TrustLine, error) {
	params := map[string]any{"account": address, "peer": issuer, "ledger_index": "validated", "limit": 400}
	var ledger uint32
	for {
		var reply struct {
			Result struct {
				Lines []struct {
					Account       string `json:"account"`
					Currency      string `json:"currency"`
					Balance       string `json:"balance"`
					Limit         string `json:"limit"`
					Freeze        bool   `json:"freeze"`
					FreezePeer    bool   `json:"freeze_peer"`
					PeerAuthorize bool   `json:"peer_authorized"`
					NoRipplePeer  bool   `json:"no_ripple_peer"`
				} `json:"lines"`
				LedgerIndex        uint32          `json:"ledger_index"`
				LedgerCurrentIndex uint32          `json:"ledger_current_index"`
				Validated          bool            `json:"validated"`
				Marker             json.RawMessage `json:"marker"`
			} `json:"result"`
		}
		if err := n.call(ctx, "account_lines", params, &reply); err != nil {
			return TrustLine{}, err
		}
		if !reply.Result.Validated {
			return TrustLine{}, errors.New(
				"XRPL account_lines did not answer from a validated ledger")
		}
		if ledger == 0 {
			ledger = reply.Result.LedgerIndex
			if ledger == 0 {
				ledger = reply.Result.LedgerCurrentIndex
			}
			if ledger == 0 {
				return TrustLine{}, errors.New("XRPL account_lines reported no ledger index")
			}
		}
		for _, line := range reply.Result.Lines {
			// Exact: addresses are case-significant and a currency's bytes are its identity.
			if line.Account != issuer || line.Currency != currency {
				continue
			}
			return n.withIssuerSettings(ctx, TrustLine{
				Present: true, Balance: line.Balance, Limit: line.Limit,
				Frozen: line.Freeze, PeerFrozen: line.FreezePeer,
				Authorized: line.PeerAuthorize, ObservedLedger: ledger,
				IssuerNoRipple: line.NoRipplePeer,
			}, issuer)
		}
		// A proxy may send marker: null, which decodes to a 4-byte RawMessage, not an empty one.
		marker := bytes.TrimSpace(reply.Result.Marker)
		if len(marker) == 0 || bytes.Equal(marker, []byte("null")) {
			return TrustLine{Present: false, ObservedLedger: ledger}, nil
		}
		if previous, ok := params["marker"].(json.RawMessage); ok && bytes.Equal(marker, previous) {
			return TrustLine{}, fmt.Errorf("XRPL account_lines for %s returned the marker it was asked with", address)
		}
		// Every page from the first answer's ledger: "validated" moves on between calls.
		params["ledger_index"], params["marker"] = ledger, json.RawMessage(marker)
	}
}

// Global Freeze and a transfer fee live on the issuer's AccountRoot, which account_lines does not report.
func (n *NodeRPC) withIssuerSettings(ctx context.Context, line TrustLine, issuer string) (TrustLine, error) {
	var reply struct {
		Result struct {
			AccountData struct {
				Account      string `json:"Account"`
				Flags        uint32 `json:"Flags"`
				TransferRate uint32 `json:"TransferRate"`
			} `json:"account_data"`
			Validated bool `json:"validated"`
		} `json:"result"`
	}
	if err := n.call(ctx, "account_info", map[string]any{
		"account": issuer, "ledger_index": line.ObservedLedger,
	}, &reply); err != nil {
		return TrustLine{}, fmt.Errorf("read the XRPL issuer %s: %w", issuer, err)
	}
	// An answer without the account would read as no freeze and no fee. Not Sequence: a pseudo-account (an AMM) has 0.
	if !reply.Result.Validated || reply.Result.AccountData.Account != issuer {
		return TrustLine{}, fmt.Errorf("XRPL account_info answered no validated account for the issuer %s", issuer)
	}
	line.IssuerGlobalFreeze = reply.Result.AccountData.Flags&lsfGlobalFreeze != 0
	line.IssuerTransferRate = reply.Result.AccountData.TransferRate
	return line, nil
}

// Only a definite never-applied result is rejected: a requeue re-signs, and two live transactions pay twice.
// tec* consumed the sequence and fee; tefALREADY and tefPAST_SEQ may be our own earlier submit.
func classifyEngineResult(code string) SendOutcome {
	switch {
	case code == "tesSUCCESS", code == "terQUEUED":
		return SendAccepted
	case strings.HasPrefix(code, "tec"):
		return SendAccepted
	case code == "tefALREADY", code == "tefPAST_SEQ":
		return SendAmbiguous
	case strings.HasPrefix(code, "tef"), strings.HasPrefix(code, "tem"):
		return SendRejected
	default:
		// ter*, tel*, and everything this deployment has never heard of.
		return SendAmbiguous
	}
}

// rippled's refusal of a request itself, inside a 200: its error code alone, as its free-text error_message can quote a
// keyed path into stored errors and logs.
type commandError struct {
	method, code string
	// The validated ledger an actNotFound answer names beside the error, as rippled's lookupLedger fills it: the
	// account is absent there. 0 when the answer names none.
	absentAt uint32
}

// The validated ledger at which the node found no such account, or 0 when its answer named none.
func AbsentAt(err error) uint32 {
	var failed *commandError
	if !errors.Is(err, ErrAccountNotFound) || !errors.As(err, &failed) {
		return 0
	}
	return failed.absentAt
}

func (e *commandError) Error() string {
	return fmt.Sprintf("XRPL %s failed: %q", e.method, e.code)
}

// A proxy that withholds a method answers 403.
var errWithheld = errors.New("the XRPL node withholds the method")

// A node that cannot take the request now; any other refusal of a simulate is a node that will not run it.
var busyCommands = map[string]bool{
	"slowDown": true, "tooBusy": true, "noNetwork": true, "noCurrent": true, "noClosed": true, "notSynced": true,
	"notReady": true, "amendmentBlocked": true, "unlBlocked": true, "wrongNetwork": true, "failedToForward": true,
	"internal": true,
}

// The engine result of the node's dry run at its open ledger; "" where it has no simulate or will not run it.
func (n *NodeRPC) Simulate(ctx context.Context, payment map[string]any) (string, error) {
	var reply struct {
		Result struct {
			EngineResult string `json:"engine_result"`
		} `json:"result"`
	}
	err := n.call(ctx, "simulate", map[string]any{"tx_json": payment}, &reply)
	var refused *commandError
	if errors.Is(err, errWithheld) || errors.As(err, &refused) && !busyCommands[refused.code] {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if reply.Result.EngineResult == "" {
		return "", errors.New("XRPL simulate answered no engine result")
	}
	return reply.Result.EngineResult, nil
}

func (n *NodeRPC) Submit(ctx context.Context, blob string) (SendOutcome, string, error) {
	var reply struct {
		Result struct {
			EngineResult string `json:"engine_result"`
			TxJSON       struct {
				Hash string `json:"hash"`
			} `json:"tx_json"`
		} `json:"result"`
	}
	if err := n.call(ctx, "submit", map[string]any{"tx_blob": blob}, &reply); err != nil {
		// The transaction may be propagating.
		return SendAmbiguous, "", err
	}
	code := reply.Result.EngineResult
	hash := NormalizeHash(reply.Result.TxJSON.Hash)
	outcome := classifyEngineResult(code)
	if outcome == SendAccepted {
		return outcome, hash, nil
	}
	// The code alone, as for a refused request: the free-text engine_result_message is the node's to write.
	return outcome, hash, fmt.Errorf("XRPL submit was %s: %q", outcome, code)
}

func (n *NodeRPC) call(ctx context.Context, method string, params map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{
		"method": method, "params": []any{params},
	})
	if err != nil {
		return fmt.Errorf("encode XRPL %s request: %w", method, err)
	}
	request, err := http.NewRequestWithContext(
		ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build XRPL %s request: %w", method, err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := httpclient.Do(n.client, request)
	if err != nil {
		return fmt.Errorf("call XRPL %s: %w", method, err)
	}
	defer func() { _ = response.Body.Close() }()
	payload, err := httpclient.ReadBody(response.Body, maxResponseBytes)
	if errors.Is(err, httpclient.ErrResponseTooLarge) {
		return fmt.Errorf("XRPL %s answered with more than %d MiB, far more than any answer to it holds: the node or "+
			"a proxy in front of it is likely broken; point XRPL_NODE_URL at another node: %w",
			method, maxResponseBytes>>20, err)
	}
	if err != nil {
		return fmt.Errorf("read XRPL %s response: %w", method, err)
	}
	if response.StatusCode != http.StatusOK {
		failed := fmt.Errorf("XRPL %s returned HTTP %d", method, response.StatusCode)
		if response.StatusCode == http.StatusForbidden {
			return fmt.Errorf("%w: %w", errWithheld, failed)
		}
		return failed
	}
	// rippled reports command failures inside a 200 with status "error".
	var status struct {
		Result struct {
			Status    string `json:"status"`
			Error     string `json:"error"`
			Validated bool   `json:"validated"`
			// A number in a result; anything else names no ledger.
			LedgerIndex any `json:"ledger_index"`
		} `json:"result"`
	}
	if err := json.Unmarshal(payload, &status); err != nil {
		return fmt.Errorf("XRPL %s returned malformed JSON: %w", method, err)
	}
	if status.Result.Status == "error" || status.Result.Error != "" {
		failed := &commandError{method: method, code: status.Result.Error}
		if index, ok := status.Result.LedgerIndex.(float64); ok && status.Result.Validated && index >= 1 &&
			index <= math.MaxUint32 && index == math.Trunc(index) {
			failed.absentAt = uint32(index)
		}
		if failed.code == "actNotFound" {
			return fmt.Errorf("%w: %w", ErrAccountNotFound, failed)
		}
		return failed
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	return nil
}

// XRPL hashes are stored as rippled spells them, bare uppercase hex (internal/chainhash); what is no hash stays as
// given.
func NormalizeHash(hash string) string {
	if canonical, err := chainhash.Transaction(chainhash.XRPL, hash); err == nil {
		return canonical
	}
	return strings.TrimSpace(hash)
}
