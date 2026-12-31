package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// The most one value of a streamed answer may span: a trace frame's input is at most its caller's memory.
const streamValueBytes = 64 << 20

// StreamCall sends one call and hands its result to read as it arrives, so an answer of any size is held a value
// at a time; ctx's byte budget, or its lack of one, holds for it. Failures keep go-ethereum's shapes: a JSON-RPC
// error is an rpc.Error, a status the transport's.
func (c *EthereumClient) StreamCall(
	ctx context.Context, method string, args []any, read func(*httpclient.JSONStream) error,
) error {
	if c == nil || c.rpcClient == nil {
		return ErrUninitialized
	}
	if c.http == nil {
		var payload json.RawMessage
		if err := c.rpcClient.CallContext(ctx, &payload, method, args...); err != nil {
			return err
		}
		return read(httpclient.NewJSONStream(bytes.NewReader(payload), streamValueBytes))
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": args})
	if err != nil {
		return fmt.Errorf("encode %s: %w", method, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The endpoint transport puts the real URL in; this placeholder is all an error can show.
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		withheldEndpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build %s: %w", method, err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	stream := httpclient.NewJSONStream(response.Body, streamValueBytes)
	if err := stream.Open('{'); err != nil {
		return err
	}
	answered := false
	var ofNull error
	if err := stream.Fields(func(key string) error {
		switch key {
		case "result":
			if answered {
				return errors.New("a second result")
			}
			answered = true
			null, err := stream.Value(read)
			if null {
				// Erigon to v3.3.0 writes a failed call's error after a null result.
				ofNull = err
				return nil
			}
			return err
		case "error":
			// A proxy may send "error":null on success: null is no error, as go-ethereum reads it.
			var failure *callError
			if err := stream.Decode(&failure); err != nil || failure == nil {
				return err
			}
			return failure
		}
		return stream.Skip()
	}); err != nil {
		return err
	}
	if !answered {
		return errors.New("the answer has no result")
	}
	if ofNull == nil {
		// As go-ethereum: a body read to its end keeps its connection. Never after an error, whose rest can be gigabytes,
		// and not for long: a node may never end a message whose answer is complete.
		defer time.AfterFunc(100*time.Millisecond, cancel).Stop()
		_, _ = io.CopyN(io.Discard, response.Body, 1<<10)
	}
	return ofNull
}

// go-ethereum's jsonError, so callers tell a missing method by its code as they do for CallContext.
type callError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *callError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("json-rpc error %d", e.Code)
	}
	return e.Message
}

func (e *callError) ErrorCode() int { return e.Code }

func (e *callError) ErrorData() any { return e.Data }
