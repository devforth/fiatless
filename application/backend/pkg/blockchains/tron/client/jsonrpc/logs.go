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

	"github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"
)

// java-tron answers at most 10,000 logs (LogBlockQuery.MAX_RESULT), each well under a kilobyte.
const maxResponseBytes = 32 << 20

const callTimeout = 30 * time.Second

type Log struct {
	// 20 bytes, 0x-prefixed, as java-tron spells a log's emitter.
	Address         string   `json:"address"`
	Topics          []string `json:"topics"`
	Data            string   `json:"data"`
	BlockNumber     string   `json:"blockNumber"`
	BlockHash       string   `json:"blockHash"`
	TransactionHash string   `json:"transactionHash"`
	Removed         bool     `json:"removed"`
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

// Logs answers the Transfer logs the contracts emitted in blocks [from, to]: contracts are 20-byte hex, topic 0x hex.
func (c *Client) Logs(ctx context.Context, from, to uint64, contracts []string, topic string) ([]Log, error) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": credits.LogsMethod,
		"params": []any{map[string]any{"address": contracts, "topics": []string{topic},
			"fromBlock": "0x" + strconv.FormatUint(from, 16), "toBlock": "0x" + strconv.FormatUint(to, 16)}}})
	if err != nil {
		return nil, err
	}
	if c.pacer != nil {
		if err := c.pacer.Wait(ctx, credits.LogsMethod); err != nil {
			return nil, err
		}
	}
	logs, err := c.post(ctx, body)
	if c.pacer != nil {
		c.pacer.Observe(credits.LogsMethod, err)
	}
	return logs, err
}

func (c *Client) post(ctx context.Context, body []byte) ([]Log, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, httpclient.Redact(err)
	}
	request.Header.Set("Content-Type", "application/json")
	if c.key != "" {
		request.Header.Set(c.header, c.key)
	}
	response, err := httpclient.Do(c.http, request)
	if err != nil {
		return nil, fmt.Errorf("Tron JSON-RPC eth_getLogs: %w", err)
	}
	defer response.Body.Close()
	raw, err := httpclient.ReadBody(response.Body, maxResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("Tron JSON-RPC eth_getLogs: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		// The refusal's own words name the plan's limit; a key never rides in the body.
		return nil, fmt.Errorf("Tron JSON-RPC eth_getLogs: HTTP %d: %.1024s", response.StatusCode, raw)
	}
	var answer struct {
		Result *[]Log    `json:"result"`
		Error  *rpcError `json:"error"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, fmt.Errorf("Tron JSON-RPC eth_getLogs answered no JSON-RPC reply: %w", err)
	}
	if answer.Error != nil {
		return nil, fmt.Errorf("Tron JSON-RPC eth_getLogs: %d %.512s", answer.Error.Code, answer.Error.Message)
	}
	if answer.Result == nil {
		return nil, errors.New("Tron JSON-RPC eth_getLogs answered no result")
	}
	return *answer.Result, nil
}
