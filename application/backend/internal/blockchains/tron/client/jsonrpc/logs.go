// Package jsonrpc reads Transfer logs over a Tron node's JSON-RPC, the one range read its gRPC lacks.
package jsonrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

const (
	// java-tron answers at most 10,000 logs (LogBlockQuery.MAX_RESULT), each well under a kilobyte.
	maxLogs          = 10_000
	maxResponseBytes = 32 << 20
	// A TVM log carries at most four topics (LOG0 to LOG4).
	maxTopics = 4
	// java-tron's code for a query matching more than maxLogs (JsonRpcTooManyResultException).
	tooManyResultsCode = -32005
)

const callTimeout = 30 * time.Second

// java-tron refuses a query matching more than 10,000 logs, and never cuts the answer short.
var ErrTooManyResults = errors.New("the query matches more logs than one answer lists")

// A null result: java-tron's answer for a block it does not hold.
var ErrNoResult = errors.New("answered no result")

type Log struct {
	// 20 bytes, 0x-prefixed, as java-tron spells a log's emitter.
	Address         string    `json:"address"`
	Topics          topicList `json:"topics"`
	Data            string    `json:"data"`
	BlockNumber     string    `json:"blockNumber"`
	BlockHash       string    `json:"blockHash"`
	TransactionHash string    `json:"transactionHash"`
	Removed         bool      `json:"removed"`
}

// Refused past maxTopics before the rest decode: one row of empty topics would otherwise decode into gigabytes.
type topicList []string

func (list *topicList) UnmarshalJSON(data []byte) error {
	// As a plain slice decodes null.
	if string(data) == "null" {
		*list = nil
		return nil
	}
	topics, err := httpclient.DecodeRows[string](data, maxTopics)
	*list = topics
	return err
}

// Number is the log's block number; an answer that spells none is refused by its reader.
func (l Log) Number() (uint64, error) {
	return strconv.ParseUint(strings.TrimPrefix(l.BlockNumber, "0x"), 16, 64)
}

type Client struct {
	url, header, key string
	http             *http.Client
	pacer            *credits.Pacer
}

// url is the node's JSON-RPC endpoint (TronGrid's https://api.trongrid.io/jsonrpc); the key rides in header.
func NewClient(url, header, key string, pacer *credits.Pacer) *Client {
	return &Client{url: url, header: header, key: key, pacer: pacer,
		http: &http.Client{Transport: httpclient.DefaultTransport}}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Head answers the newest block the node holds: java-tron cuts a logs answer there with no error.
func (c *Client) Head(ctx context.Context) (uint64, error) {
	result, err := c.call(ctx, credits.BlockNumberMethod, []any{})
	if err != nil {
		return 0, err
	}
	var number string
	if err := json.Unmarshal(result, &number); err != nil {
		return 0, fmt.Errorf("Tron JSON-RPC eth_blockNumber answered no block number: %w", err)
	}
	head, err := strconv.ParseUint(strings.TrimPrefix(number, "0x"), 16, 64)
	if err != nil {
		// Its reason alone: a NumError quotes the whole answer, which a provider's page may fill with the request's URL.
		return 0, fmt.Errorf("Tron JSON-RPC eth_blockNumber answered no hex block number: %w", errors.Unwrap(err))
	}
	return head, nil
}

// BlockHash answers the hash of the block the node holds at number, 0x-prefixed as java-tron spells a log's blockHash.
func (c *Client) BlockHash(ctx context.Context, number uint64) (string, error) {
	result, err := c.call(ctx, credits.BlockByNumberMethod, []any{"0x" + strconv.FormatUint(number, 16), false})
	if err != nil {
		return "", err
	}
	var block struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(result, &block); err != nil {
		return "", fmt.Errorf("Tron JSON-RPC eth_getBlockByNumber answered no block: %w", err)
	}
	return block.Hash, nil
}

// Logs answers the Transfer logs the contracts emitted in blocks [from, to]: contracts are 20-byte hex, topic 0x hex.
func (c *Client) Logs(ctx context.Context, from, to uint64, contracts []string, topic string) ([]Log, error) {
	result, err := c.call(ctx, credits.LogsMethod, []any{map[string]any{"address": contracts, "topics": []string{topic},
		"fromBlock": "0x" + strconv.FormatUint(from, 16), "toBlock": "0x" + strconv.FormatUint(to, 16)}})
	if err != nil {
		return nil, err
	}
	// Refused past what java-tron lists before the rest decode: a body of empty rows decodes into gigabytes.
	logs, err := httpclient.DecodeRows[Log](result, maxLogs)
	if err != nil {
		return nil, fmt.Errorf("Tron JSON-RPC eth_getLogs: %w", err)
	}
	return logs, nil
}

func (c *Client) call(ctx context.Context, method string, params []any) (json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if c.pacer != nil {
		if err := c.pacer.Wait(ctx, method); err != nil {
			return nil, err
		}
	}
	result, err := c.post(ctx, method, body)
	if c.pacer != nil {
		c.pacer.Observe(method, err)
	}
	return result, err
}

func (c *Client) post(ctx context.Context, method string, body []byte) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, httpclient.Redact(err)
	}
	request.Header.Set("Content-Type", "application/json")
	// No transparent gzip: the ceiling counts what crossed the wire, not what a few bytes inflate to.
	request.Header.Set("Accept-Encoding", "identity")
	if c.key != "" {
		request.Header.Set(c.header, c.key)
	}
	response, err := httpclient.Do(c.http, request)
	if err != nil {
		return nil, fmt.Errorf("Tron JSON-RPC %s: %w", method, err)
	}
	defer response.Body.Close()
	raw, err := httpclient.ReadBody(response.Body, maxResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("Tron JSON-RPC %s: %w", method, err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Tron JSON-RPC %s: HTTP %d%s", method, response.StatusCode, refusal(1024, raw))
	}
	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, fmt.Errorf("Tron JSON-RPC %s answered no JSON-RPC reply: %w", method, err)
	}
	if len(answer.Error) > 0 && string(answer.Error) != "null" {
		var refused rpcError
		if err := json.Unmarshal(answer.Error, &refused); err != nil {
			// java-tron's own limiter answers 200 with {"Error": "<its words>"}, which name the limit to the pacer.
			var words string
			if json.Unmarshal(answer.Error, &words) != nil {
				return nil, fmt.Errorf("Tron JSON-RPC %s answered no JSON-RPC reply: %w", method, err)
			}
			return nil, fmt.Errorf("Tron JSON-RPC %s: refused%s", method, refusal(512, words))
		}
		if refused.Code == tooManyResultsCode {
			return nil, fmt.Errorf("Tron JSON-RPC %s: %w: %d%s", method, ErrTooManyResults, refused.Code,
				refusal(512, refused.Message))
		}
		return nil, fmt.Errorf("Tron JSON-RPC %s: %d%s", method, refused.Code, refusal(512, refused.Message))
	}
	if len(answer.Result) == 0 || string(answer.Result) == "null" {
		return nil, fmt.Errorf("Tron JSON-RPC %s %w", method, ErrNoResult)
	}
	return answer.Result, nil
}

// What the pacer reads in a refusal's first runes, in its own words: a provider's page or message may echo the node's
// URL and the key in it.
func refusal(runes int, words any) string {
	read, _ := credits.ParseRefusal(fmt.Errorf("%.*s", runes, words))
	if said := read.Words(); said != "" {
		return ": " + said
	}
	return ""
}
