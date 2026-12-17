// Package bitcointest streams test blocks as the node client does; production code never imports it.
package bitcointest

import (
	"bytes"
	"encoding/json"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// Stream hands a getblock result held in memory to read, just inside its object, as StreamBlock does.
func Stream(raw json.RawMessage, err error, read func(*httpclient.JSONStream) error) error {
	if err != nil {
		return err
	}
	stream := httpclient.NewJSONStream(bytes.NewReader(raw), 64<<20)
	if err := stream.Open('{'); err != nil {
		return err
	}
	return read(stream)
}
