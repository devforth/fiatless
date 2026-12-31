package client

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// A node's gzip answer counts against the ceiling as it inflates, so kilobytes on the wire cannot become an answer
// go-ethereum holds whole; a streamed call meets it too, unless it is marked Unbudgeted, as only the traces are.
func TestAWholeAnswerPastTheCeilingIsRefusedAsItInflates(t *testing.T) {
	const ceiling = 1 << 20
	var compressed bytes.Buffer
	zipper := gzip.NewWriter(&compressed)
	_, _ = io.WriteString(zipper, `{"jsonrpc":"2.0","id":1,"result":[`+strings.Repeat(`0,`, ceiling)+`0]}`)
	_ = zipper.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}))
	defer server.Close()
	client, err := NewRestrictedEthereumClient(server.URL+"/key", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.http.Transport.(*restrictedRPCEndpointTransport).maxAnswer = ceiling

	var whole json.RawMessage
	err = client.rpcClient.CallContext(context.Background(), &whole, "eth_getBlockReceipts", "0x1")
	if !errors.Is(err, httpclient.ErrResponseTooLarge) {
		t.Fatalf("a %d KiB gzip answer inflating past %d bytes = %v, want ErrResponseTooLarge",
			compressed.Len()>>10, ceiling, err)
	}
	read := 0
	count := func(stream *httpclient.JSONStream) error {
		return stream.Array(func() error {
			read++
			return stream.Skip()
		})
	}
	err = client.StreamCall(context.Background(), "eth_getTransactionReceipt", []any{"0x1"}, count)
	if !errors.Is(err, httpclient.ErrResponseTooLarge) {
		t.Fatalf("a streamed call past %d bytes read %d values, %v; want ErrResponseTooLarge", ceiling, read, err)
	}
	read = 0
	err = client.StreamCall(httpclient.Unbudgeted(context.Background()), "debug_traceBlockByNumber", []any{"0x1"}, count)
	if err != nil || read != ceiling+1 {
		t.Fatalf("the streamed call read %d values, %v; want all %d", read, err, ceiling+1)
	}
}
