// Package xrploutbound is XRPL's durable withdrawal execution lane.
//
// The account Sequence makes two signings mutually exclusive, and
// LastLedgerSequence makes a signed transaction provably dead once the chain
// validates past it, so xrpl_transaction_intents_validate admits a new intent
// only at the same sequence or once the previous one is provably absent. What
// the chain cannot say is which happened when the node never answered: such a
// send parks in `broadcast` and Recover resolves it against the ingested chain.
package xrploutbound

import (
	"fiatless/internal/outbound"

	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// maxResponseBytes bounds one reply. account_info and submit are small; a
// response beyond this is a misconfigured endpoint, not an XRPL node.
const maxResponseBytes = 4 << 20

// SendOutcome is what a broadcast attempt established.
type SendOutcome = outbound.SendOutcome

const (
	SendAccepted = outbound.SendAccepted
	SendRejected = outbound.SendRejected
	// SendAmbiguous resolves against the chain: the transaction appears in a
	// validated ledger, or the ingested chain passes its LastLedgerSequence
	// without it. Until then a re-sign could be included alongside it.
	SendAmbiguous = outbound.SendAmbiguous
)

// NodeRPC speaks rippled's JSON-RPC directly. The xrpl-go client builds its own
// context and sleeps between retries, so a cancelled operation could not abort
// an in-flight call.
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

// AccountState is what a signing needs to know about the sending account, read
// in one account_info call so no two fields describe different moments.
type AccountState struct {
	// Sequence is the next sequence number this account will accept.
	Sequence uint32
	// ValidatedLedger is the base for LastLedgerSequence.
	ValidatedLedger uint32
	// BalanceDrops and OwnerCount are the reserve inputs: an account may only
	// spend down to base + owner_count * increment.
	BalanceDrops int64
	OwnerCount   int64
}

// AccountState reads the account's next sequence, its reserve inputs, and the
// validated ledger index.
func (n *NodeRPC) AccountState(ctx context.Context, address string) (AccountState, error) {
	var reply struct {
		Result struct {
			AccountData struct {
				Sequence uint32 `json:"Sequence"`
				// Drops, as a string on the wire.
				Balance    string `json:"Balance"`
				OwnerCount int64  `json:"OwnerCount"`
			} `json:"account_data"`
			LedgerCurrentIndex uint32 `json:"ledger_current_index"`
			LedgerIndex        uint32 `json:"ledger_index"`
			Validated          bool   `json:"validated"`
		} `json:"result"`
	}
	// The current ledger is still open, so a sequence read from it may be stale
	// by signing time; ask for the validated one.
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
		// Never default to zero: zero reads as "entirely reserve", refuses every
		// payment, and looks exactly like an empty treasury.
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
	}, nil
}

// NetworkReserve is the network's current reserve parameters, in drops. They
// are amendable, so they are read rather than hardcoded.
type NetworkReserve struct {
	BaseDrops      int64
	IncrementDrops int64
}

// NetworkReserve reads the reserve parameters from server_state, which reports
// drops as integers; server_info reports XRP as a float.
func (n *NodeRPC) NetworkReserve(ctx context.Context) (NetworkReserve, error) {
	var reply struct {
		Result struct {
			State struct {
				ValidatedLedger struct {
					ReserveBase      int64 `json:"reserve_base"`
					ReserveIncrement int64 `json:"reserve_inc"`
				} `json:"validated_ledger"`
			} `json:"state"`
		} `json:"result"`
	}
	if err := n.call(ctx, "server_state", map[string]any{}, &reply); err != nil {
		return NetworkReserve{}, err
	}
	ledger := reply.Result.State.ValidatedLedger
	if ledger.ReserveBase <= 0 || ledger.ReserveIncrement <= 0 {
		return NetworkReserve{}, errors.New(
			"XRPL server_state reported no validated-ledger reserve parameters")
	}
	return NetworkReserve{
		BaseDrops: ledger.ReserveBase, IncrementDrops: ledger.ReserveIncrement,
	}, nil
}

// TrustLine is one account's trust line for one issued currency, as the node
// reports it.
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
	Authorized bool
	// ObservedLedger is the validated ledger the answer came from.
	ObservedLedger uint32
}

// TrustLine reads one account's line to one issuer for one currency. The peer
// parameter scopes the query: by currency alone, another issuer's currency of
// the same name would match.
func (n *NodeRPC) TrustLine(
	ctx context.Context, address, currency, issuer string,
) (TrustLine, error) {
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
			} `json:"lines"`
			LedgerIndex        uint32          `json:"ledger_index"`
			LedgerCurrentIndex uint32          `json:"ledger_current_index"`
			Validated          bool            `json:"validated"`
			Marker             json.RawMessage `json:"marker"`
		} `json:"result"`
	}
	if err := n.call(ctx, "account_lines", map[string]any{
		"account": address, "peer": issuer, "ledger_index": "validated",
	}, &reply); err != nil {
		return TrustLine{}, err
	}
	if !reply.Result.Validated {
		return TrustLine{}, errors.New(
			"XRPL account_lines did not answer from a validated ledger")
	}
	ledger := reply.Result.LedgerIndex
	if ledger == 0 {
		ledger = reply.Result.LedgerCurrentIndex
	}
	if ledger == 0 {
		return TrustLine{}, errors.New("XRPL account_lines reported no ledger index")
	}
	if len(reply.Result.Marker) > 0 {
		// A marker means a partial answer, and a partial answer without the line
		// reads exactly like the line not existing.
		return TrustLine{}, fmt.Errorf(
			"XRPL account_lines for %s peer %s is paginated; the answer is partial",
			address, issuer)
	}
	for _, line := range reply.Result.Lines {
		// Exact comparison: addresses are case-significant base58 and a
		// currency's ASCII bytes are its identity.
		if line.Account != issuer || line.Currency != currency {
			continue
		}
		return TrustLine{
			Present: true, Balance: line.Balance, Limit: line.Limit,
			Frozen: line.Freeze, PeerFrozen: line.FreezePeer,
			Authorized: line.PeerAuthorize, ObservedLedger: ledger,
		}, nil
	}
	return TrustLine{Present: false, ObservedLedger: ledger}, nil
}

// classifyEngineResult maps rippled's engine_result onto what the lane may do
// next. Only a definite "never applied, never will" is rejected, because a
// requeue re-signs at a new sequence and two includable transactions pay twice.
// tesSUCCESS and terQUEUED are live, and tec* is in a validated ledger with its
// sequence consumed and fee burned, so all are accepted. tefALREADY and
// tefPAST_SEQ may describe our own earlier submit, other ter* may still apply,
// tel* is one server's local failure, and an unknown code proves nothing, so
// all are ambiguous. The remaining tef* and tem* are rejected.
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

// Submit broadcasts a signed transaction blob and classifies the answer.
func (n *NodeRPC) Submit(ctx context.Context, blob string) (SendOutcome, string, error) {
	var reply struct {
		Result struct {
			EngineResult  string `json:"engine_result"`
			EngineMessage string `json:"engine_result_message"`
			TxJSON        struct {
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
	// The error carries the engine code so the attempt row records which result
	// produced the outcome.
	return outcome, hash, fmt.Errorf("XRPL submit was %s: %s (%s)",
		outcome, code, reply.Result.EngineMessage)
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
	response, err := n.client.Do(request)
	if err != nil {
		return fmt.Errorf("call XRPL %s: %w", method, err)
	}
	defer func() { _ = response.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("read XRPL %s response: %w", method, err)
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("XRPL %s returned HTTP %s", method, response.Status)
	}
	// A command-level failure arrives inside a 200 with status "error", so the
	// body has to be inspected rather than the status trusted.
	var status struct {
		Result struct {
			Status       string `json:"status"`
			Error        string `json:"error"`
			ErrorMessage string `json:"error_message"`
		} `json:"result"`
	}
	if err := json.Unmarshal(payload, &status); err != nil {
		return fmt.Errorf("XRPL %s returned malformed JSON: %w", method, err)
	}
	if status.Result.Status == "error" || status.Result.Error != "" {
		return fmt.Errorf("XRPL %s failed: %s (%s)",
			method, status.Result.Error, status.Result.ErrorMessage)
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return fmt.Errorf("decode XRPL %s response: %w", method, err)
	}
	return nil
}

// NormalizeHash converts rippled's uppercase bare hex into the 0x-prefixed
// lowercase spelling every chain here stores and the hash CHECKs enforce.
func NormalizeHash(hash string) string {
	trimmed := strings.ToLower(strings.TrimSpace(hash))
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "0x") {
		return trimmed
	}
	return "0x" + trimmed
}
