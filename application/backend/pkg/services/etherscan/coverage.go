package etherscan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// BlockIdentity is the minimum boundary identity returned by the provider's
// eth_getBlockByNumber proxy endpoint. Availability of this block does not by
// itself prove that separate account/log indexes have caught up.
type BlockIdentity struct {
	Number string `json:"number"`
	Hash   string `json:"hash"`
}

// GetBlockByNumber retrieves one exact historical block identity. It exists
// for bounded history verification and must not be used as a live scanner or
// head source.
func (c *Client) GetBlockByNumber(
	ctx context.Context,
	chainID int64,
	blockNumber int64,
) (BlockIdentity, error) {
	if c == nil || chainID <= 0 || blockNumber < 0 {
		return BlockIdentity{}, errors.New("etherscan eth_getBlockByNumber: invalid request")
	}
	const action = "eth_getBlockByNumber"
	q := url.Values{
		"chainid": {strconv.FormatInt(chainID, 10)},
		"module":  {"proxy"},
		"action":  {action},
		"tag":     {"0x" + strconv.FormatInt(blockNumber, 16)},
		"boolean": {"false"},
		"apikey":  {c.apiKey},
	}
	body, err := c.get(ctx, action, q)
	if err != nil {
		return BlockIdentity{}, err
	}
	var envelope struct {
		Status  string          `json:"status"`
		Message string          `json:"message"`
		Result  json.RawMessage `json:"result"`
		Error   *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return BlockIdentity{}, fmt.Errorf("etherscan %s: malformed response: %w", action, err)
	}
	if envelope.Error != nil {
		return BlockIdentity{}, classifyError(action, "NOTOK", envelope.Error.Message)
	}
	if envelope.Status != "" && envelope.Status != "1" {
		var detail string
		_ = json.Unmarshal(envelope.Result, &detail)
		return BlockIdentity{}, classifyError(action, envelope.Message, detail)
	}
	trimmed := strings.TrimSpace(string(envelope.Result))
	if trimmed == "" || trimmed == "null" {
		return BlockIdentity{}, fmt.Errorf("%w (%s)", ErrProxyResultNotFound, action)
	}
	var detail string
	if json.Unmarshal(envelope.Result, &detail) == nil {
		return BlockIdentity{}, classifyError(action, envelope.Message, detail)
	}
	var block BlockIdentity
	if err := json.Unmarshal(envelope.Result, &block); err != nil {
		return BlockIdentity{}, fmt.Errorf("etherscan %s: malformed result: %w", action, err)
	}
	if block.Number == "" || block.Hash == "" {
		return BlockIdentity{}, fmt.Errorf("etherscan %s: malformed result: missing block identity", action)
	}
	return block, nil
}
