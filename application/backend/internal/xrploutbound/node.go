// Package xrploutbound is XRPL's durable withdrawal execution lane.
//
// # XRPL is the best-protected of the five chains, and the lane is shaped by that
//
// EVM has a nonce but must reconstruct a non-delivery proof from account state.
// Tron has a definitive expiry but nothing on chain stops two signings from both
// landing. Bitcoin's outpoint is enforced by the chain but nothing ever expires.
// XRPL has BOTH halves:
//
//   - Sequence is a strict per-account nonce, consumed on inclusion and rejected
//     for anything else, so two transactions at one sequence are mutually
//     exclusive exactly as on EVM. Re-signing at the same sequence is therefore
//     free, which is what makes a fee bump safe.
//   - LastLedgerSequence caps validity. Once a ledger at or above it is
//     validated, the transaction can never be included by anyone — Tron's proof
//     without Tron's clock dependence, because a ledger index cannot drift.
//
// So this lane needs no reconciliation of account state: migration 44 admits a
// new intent when it reuses the sequence, or when the previous one is provably
// dead. What neither half supplies is knowledge of WHICH happened when the node
// never answered, so a send with no answer parks in `broadcast` and Recover
// frees it against the ingested chain — the window closing is half that proof,
// the hash's absence is the other half. That same loop owns every other state a
// crash can leave behind, because they all resolve against the same evidence.
package xrploutbound

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// maxResponseBytes bounds one reply. account_info and submit are small; a
// response beyond this is a misconfigured endpoint, not an XRPL node.
const maxResponseBytes = 4 << 20

// SendOutcome is what a broadcast attempt established.
type SendOutcome string

const (
	SendAccepted SendOutcome = "accepted"
	SendRejected SendOutcome = "rejected"
	// SendAmbiguous means the outcome is unknown. It resolves against the chain,
	// not against this process: either the transaction appears in a validated
	// ledger, or the ingested chain passes its LastLedgerSequence without it.
	// Until one of those happens the withdrawal stays parked, because a re-sign
	// would carry a second sequence and both could still be included.
	SendAmbiguous SendOutcome = "ambiguous"
)

// NodeRPC speaks rippled's JSON-RPC directly.
//
// It does not use the xrpl-go client, for the same reason the canonical XRPL
// source does not: that client builds its own context and sleeps between
// retries, so a cancelled operation cannot abort an in-flight call and a lease
// outlives the work it is protecting.
type NodeRPC struct {
	url    string
	client *http.Client
}

func NewNodeRPC(url string, client *http.Client) (*NodeRPC, error) {
	if strings.TrimSpace(url) == "" {
		return nil, errors.New("XRPL outbound node requires a JSON-RPC URL")
	}
	if client == nil {
		// Refused rather than defaulted: an unlimited sender against a shared
		// public node gets the deployment banned, silently, at 3am.
		return nil, errors.New("XRPL outbound node requires an HTTP client")
	}
	return &NodeRPC{url: strings.TrimRight(url, "/"), client: client}, nil
}

// AccountState is what a signing needs to know about the sending account.
type AccountState struct {
	// Sequence is the next sequence number this account will accept.
	Sequence uint32
	// ValidatedLedger is the highest ledger the node considers validated. It is
	// the base for LastLedgerSequence, and it is read in the SAME call as the
	// sequence so the two cannot describe different moments.
	ValidatedLedger uint32
}

// AccountState reads the account's next sequence and the validated ledger index.
func (n *NodeRPC) AccountState(ctx context.Context, address string) (AccountState, error) {
	var reply struct {
		Result struct {
			AccountData struct {
				Sequence uint32 `json:"Sequence"`
			} `json:"account_data"`
			LedgerCurrentIndex uint32 `json:"ledger_current_index"`
			LedgerIndex        uint32 `json:"ledger_index"`
			Validated          bool   `json:"validated"`
		} `json:"result"`
	}
	// `validated` is requested explicitly: the current ledger is still open and
	// its contents can change, so a sequence read from it may already be stale
	// by the time the transaction is signed.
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
	return AccountState{
		Sequence: reply.Result.AccountData.Sequence, ValidatedLedger: ledger,
	}, nil
}

// classifyEngineResult maps rippled's engine_result onto what this lane is
// allowed to do next.
//
// # The question each class answers is not "did it work"
//
// The engine result is advisory: only a validated ledger settles anything. What
// this lane needs from it is narrower, and only three answers exist —
//
//	accepted   a signed transaction may be, or already is, in a ledger. Park in
//	           `broadcast` and let settlement claim it by hash.
//	rejected   this transaction was never applied and never can be, so re-signing
//	           is safe. This is the ONLY answer that may requeue.
//	ambiguous  nothing was established. Park, and resolve against the chain.
//
// So the classification asks two things of each family: did anything consume the
// account sequence, and could this transaction still be included later? Anything
// that cannot answer BOTH with a definite no is ambiguous, because a requeue
// re-signs — at a new sequence once the old window closes — and two includable
// transactions for one obligation pay the customer twice.
//
//	tesSUCCESS   provisionally applied. Accepted.
//	terQUEUED    accepted into the node's queue for a later ledger. It is live,
//	             so it is accepted rather than merely ambiguous.
//	tec*         IN a validated ledger: the sequence is consumed and the fee is
//	             burned. Accepted — re-signing at that sequence would be refused
//	             by the network, and calling it a rejection would hide a fee that
//	             really was charged. This mapping is load-bearing; see
//	             TestATecClassXRPLResultDoesNotPay.
//	ter* (rest)  not applied now, "could apply successfully in a future ledger".
//	             Ambiguous.
//	tefALREADY   "the same exact transaction has already been applied" — our own
//	             hash may be on chain right now. Ambiguous, never rejected.
//	tefPAST_SEQ  something already consumed this sequence, and that something may
//	             be an earlier submit of this very transaction. Ambiguous.
//	tef* (rest)  never applied and can never apply — tefBAD_SIGNATURE and its
//	             siblings describe a transaction no ledger ever saw. Rejected.
//	tem*         malformed: "no server anywhere can apply" it, so nothing landed
//	             and nothing will. Rejected.
//	tel*         a LOCAL failure of this one server; another server, or a later
//	             resubmission, may apply the same bytes. Ambiguous — this is the
//	             family the old default swept into "rejected".
//	unknown      ambiguous. An unrecognised code proves nothing, and a future
//	             rippled release naming an accepted state must not requeue.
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
		// Never reached a decision. The transaction may be propagating.
		return SendAmbiguous, "", err
	}
	code := reply.Result.EngineResult
	hash := NormalizeHash(reply.Result.TxJSON.Hash)
	outcome := classifyEngineResult(code)
	if outcome == SendAccepted {
		return outcome, hash, nil
	}
	// The code travels in the error so the attempt row records WHICH result
	// produced the outcome; the outcome itself is what the lane acts on.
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

// NormalizeHash converts rippled's UPPERCASE bare hex into this deployment's one
// spelling.
//
// Every chain here stores hashes 0x-prefixed and lowercase, and the CHECKs
// enforce it. Recording rippled's form would let one transaction exist under two
// identities, and settlement would never match a broadcast to its own ingested
// transaction.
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
