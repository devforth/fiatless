package esplora

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// 25 reveals of 400 KB inscriptions paying one address: witness and script asm in hex pass 32 MiB, where the
// page was cut, read as malformed, and spent the wallet's attempts.
func TestAPageOfTwentyFiveInscriptionsPastThirtyTwoMiBIsRead(t *testing.T) {
	envelope := strings.Repeat("ab", 400_000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "[")
		for index := range 25 {
			if index > 0 {
				_, _ = fmt.Fprint(w, ",")
			}
			_, _ = fmt.Fprintf(w, `{"txid":"%064x","vin":[{"txid":"%064x","vout":0,"witness":[%q],`+
				`"inner_witnessscript_asm":"OP_PUSHBYTES %s"}],"vout":[{"scriptpubkey_address":"bc1qwallet",`+
				`"value":330}],"status":{"confirmed":true,"block_height":%d}}`,
				index+1, index+1000, envelope, envelope, 870000+index)
		}
		_, _ = fmt.Fprint(w, "]")
	}))
	defer server.Close()

	rows, err := NewClient(server.URL, 0, nil).ListAddressTransactions(context.Background(), "bc1qwallet", "")
	if err != nil {
		t.Fatalf("a valid page of 25 inscriptions was refused: %v", err)
	}
	if len(rows) != 25 || rows[24].Status.BlockHeight != 870024 || !rows[24].Status.Confirmed {
		t.Fatalf("read %d rows, want all 25 with their heights", len(rows))
	}
}

// The ceiling is eight times what it was, so what a body decodes into must not grow with it: a row's inputs and
// outputs are never decoded, and a page past 25 rows is refused before the rest is.
func TestAnIndexAnswerOfEmptyRowsOrOutputsDecodesIntoNothing(t *testing.T) {
	outputs := `[{"txid":"` + strings.Repeat("a", 64) + `","vout":[` + strings.TrimSuffix(strings.Repeat("{},", 20<<20), ",") +
		`],"status":{"confirmed":true,"block_height":7}}]`
	rows := "[" + strings.TrimSuffix(strings.Repeat(`{"status":{}},`, 26), ",") + "]"
	for name, body := range map[string]string{"20 million outputs": outputs, "26 rows": rows} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, body)
		}))
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		page, err := NewClient(server.URL, 0, nil).ListAddressTransactions(context.Background(), "bc1qwallet", "")
		runtime.ReadMemStats(&after)
		server.Close()
		allocated := after.TotalAlloc - before.TotalAlloc
		if name == "26 rows" {
			if !errors.Is(err, httpclient.ErrTooManyRows) {
				t.Fatalf("%s = %d rows, %v; want the named refusal", name, len(page), err)
			}
			continue
		}
		// The body is 60 MiB; decoded, its outputs were 56 bytes each: over a gigabyte.
		if err != nil || len(page) != 1 || allocated > 512<<20 {
			t.Fatalf("%s = %d rows, %v, %d MiB allocated", name, len(page), err, allocated>>20)
		}
		t.Logf("%s: %d MiB allocated, sending and reading included", name, allocated>>20)
	}
}

// A value no valid row holds is a broken index's: refused by name, as the history lane's too-large code reads it.
func TestAValueNoRowCouldHoldIsRefusedByName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"txid":"%064x","vin":[{"inner_witnessscript_asm":"%s"}],"status":{"confirmed":true}}]`,
			1, strings.Repeat("OP_1 ", 400))
	}))
	defer server.Close()
	client := NewClient(server.URL, 0, nil)
	if client.maxValueBytes != 256<<20 {
		t.Fatalf("the value limit is %d bytes, want 256 MiB", client.maxValueBytes)
	}
	client.maxValueBytes = 1 << 10
	if _, err := client.ListAddressTransactions(context.Background(), "bc1qwallet", ""); !errors.Is(err, httpclient.ErrResponseTooLarge) {
		t.Fatalf("a 2,000-byte value at a 1 KiB limit = %v, want the named refusal", err)
	}
}

// A connection broken after a full page is a failed read, which history tries again, not a page of too many rows, which
// it never does.
func TestAPageCutAfterItsLastRowIsAFailedRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "["+strings.TrimSuffix(strings.Repeat(`{"status":{}},`, PageSize), ","))
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	page, err := NewClient(server.URL, 0, nil).ListAddressTransactions(context.Background(), "bc1qwallet", "")
	if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, httpclient.ErrTooManyRows) {
		t.Fatalf("a page cut after %d rows = %d rows, %v; want the broken connection", PageSize, len(page), err)
	}
}
