package esplora

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// A page arriving slowly runs past the stall time many times over, as a protocol-maximum page needs some 43 MB/s
// to arrive in a fixed 30 s; a page that stops arriving is stopped by name.
func TestAPageThatKeepsArrivingIsReadAndOneThatStallsIsStopped(t *testing.T) {
	const stall = 200 * time.Millisecond
	serve := func(gap time.Duration) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, "[")
			for index := range PageSize {
				if index > 0 {
					_, _ = fmt.Fprint(w, ",")
				}
				_, _ = fmt.Fprintf(w, `{"txid":"%064x","status":{"confirmed":true,"block_height":%d}}`, index+1, 870000+index)
				w.(http.Flusher).Flush()
				select {
				case <-time.After(gap):
				case <-r.Context().Done():
					return
				}
			}
			_, _ = fmt.Fprint(w, "]")
		}))
		t.Cleanup(server.Close)
		return server
	}

	started := time.Now()
	rows, err := newClient(serve(stall/4).URL, 0, nil, stall).ListAddressTransactions(context.Background(), "bc1qwallet", "")
	if err != nil || len(rows) != PageSize {
		t.Fatalf("a page arriving for %s, never %s apart = %d rows, %v", time.Since(started), stall, len(rows), err)
	}
	_, err = newClient(serve(time.Hour).URL, 0, nil, stall).ListAddressTransactions(context.Background(), "bc1qwallet", "")
	if !errors.Is(err, httpclient.ErrStalled) {
		t.Fatalf("a page that stopped arriving = %v, want it stopped by name", err)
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

// A row of a 4 MB tapscript spend: its asm runs to some 52 MB, and a page holds 25. Read a row at a time and a
// token at a time, keeping txid and status, the page is read whole in memory of one token.
// FIATLESS_ESPLORA_PROTOCOL_MAX=1 serves rows at full size; by default a sixteenth.
func TestAPageOfTheLargestRowsIsReadInMemoryOfOneToken(t *testing.T) {
	asm := 52 << 20 / 16
	if os.Getenv("FIATLESS_ESPLORA_PROTOCOL_MAX") == "1" {
		asm = 52 << 20
	}
	script := strings.Repeat("OP_SUCCESS80 ", asm/13)
	var served atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		write := func(part string) {
			written, _ := io.WriteString(w, part)
			served.Add(int64(written))
		}
		write("[")
		for index := range PageSize {
			if index > 0 {
				write(",")
			}
			write(fmt.Sprintf(`{"txid":"%064x","vin":[{"txid":"%064x","vout":0,"inner_witnessscript_asm":"`,
				index+1, index+1000))
			write(script)
			write(fmt.Sprintf(`"}],"vout":[{"scriptpubkey_address":"bc1qwallet","value":330}],`+
				`"status":{"confirmed":true,"block_height":%d}}`, 870000+index))
		}
		write("]")
	}))
	defer server.Close()

	live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	runtime.GC()
	var peak atomic.Uint64
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				metrics.Read(live)
				peak.Store(max(peak.Load(), live[0].Value.Uint64()))
			}
		}
	}()
	started := time.Now()
	rows, err := NewClient(server.URL, 0, nil).ListAddressTransactions(context.Background(), "bc1qwallet", "")
	elapsed := time.Since(started)
	close(stop)
	<-sampled
	if err != nil || len(rows) != PageSize || rows[PageSize-1].Status.BlockHeight != 870024 {
		t.Fatalf("read %d rows: %v", len(rows), err)
	}
	t.Logf("a page of %d rows, %d MiB answered, read in %s with a live heap peak of %d MiB", PageSize,
		served.Load()>>20, elapsed.Round(time.Millisecond), peak.Load()>>20)
	// One asm token: in the decoder's buffer, which doubles past it, and as a string; and the script served.
	if limit := uint64(5*asm) + 16<<20; peak.Load() > limit {
		t.Errorf("the live heap peaked at %d MiB, past %d MiB: more than one row's token is held",
			peak.Load()>>20, limit>>20)
	}
}
