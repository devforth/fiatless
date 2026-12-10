// Package mainnetcorpus serves real mainnet node answers for the launch assets (Tron TRX and USDT; Ethereum ETH,
// USDT and USDC; BSC BNB, USDT and USDC) to the product's own clients, so tests run the product's parsers on them
// offline.
//
// Re-record from the public endpoints (PublicNode, drpc for traced blocks, TronGrid), with no keys, at most four
// requests a second (TronGrid: about one):
//
//	FIATLESS_MAINNETCORPUS_RECORD=1 go test ./internal/mainnetcorpus -count=1
//
// A recording run picks fresh blocks, transactions and holders (testdata/manifest.json) and replaces every
// answer, so no answer outlives the blocks it was asked about.
package mainnetcorpus

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"
)

const RecordVariable = "FIATLESS_MAINNETCORPUS_RECORD"

// The pause before each live request while recording.
const recordPause = 250 * time.Millisecond

// Set only by this package's TestMain, so no other package's test can rewrite the corpus.
var recordLive bool

func Recording() bool { return recordLive }

// Beside this file, so a test in any package finds the same corpus.
func testdataPath(name string) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "testdata", name)
}

// One file per chain; a recording run replaces it whole.
type corpus[E any] struct {
	file string
	key  func(E) string

	mu      sync.Mutex
	answers map[string]E
}

type savable interface{ save() error }

var (
	corporaMu sync.Mutex
	corpora   = map[string]savable{}
)

// Shared by every server of the chain in this process, so a recording collects all of them.
func openCorpus[E any](file string, key func(E) string) (*corpus[E], error) {
	corporaMu.Lock()
	defer corporaMu.Unlock()
	if open, ok := corpora[file]; ok {
		return open.(*corpus[E]), nil
	}
	opened := &corpus[E]{file: file, key: key, answers: map[string]E{}}
	if !recordLive {
		var answers []E
		if err := readGzipJSON(file, &answers); err != nil {
			return nil, err
		}
		for _, answer := range answers {
			opened.answers[key(answer)] = answer
		}
	}
	corpora[file] = opened
	return opened, nil
}

func (c *corpus[E]) lookup(key string) (E, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	answer, ok := c.answers[key]
	return answer, ok
}

func (c *corpus[E]) store(answer E) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answers[c.key(answer)] = answer
}

// Sorted by key, so a re-recording diffs by content only.
func (c *corpus[E]) save() error {
	c.mu.Lock()
	keys := slices.Sorted(maps.Keys(c.answers))
	answers := make([]E, 0, len(keys))
	for _, key := range keys {
		answers = append(answers, c.answers[key])
	}
	c.mu.Unlock()
	return writeGzipJSON(c.file, answers)
}

// Called by TestMain after a recording run.
func saveCorpora() error {
	corporaMu.Lock()
	defer corporaMu.Unlock()
	var failed []error
	for _, opened := range corpora {
		failed = append(failed, opened.save())
	}
	return errors.Join(failed...)
}

func readGzipJSON(name string, value any) error {
	file, err := os.Open(testdataPath(name))
	if err != nil {
		return fmt.Errorf("open the mainnet corpus %s: %w", name, err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("read the mainnet corpus %s: %w", name, err)
	}
	defer reader.Close()
	if err := json.NewDecoder(reader).Decode(value); err != nil {
		return fmt.Errorf("decode the mainnet corpus %s: %w", name, err)
	}
	return nil
}

// One answer per line, compact, so a recorded answer is served byte for byte and a re-recording diffs by line.
func writeGzipJSON[E any](name string, answers []E) error {
	encoded := []byte("[\n")
	for index, answer := range answers {
		line, err := json.Marshal(answer)
		if err != nil {
			return fmt.Errorf("encode the mainnet corpus %s: %w", name, err)
		}
		if index > 0 {
			encoded = append(encoded, ",\n"...)
		}
		encoded = append(encoded, line...)
	}
	encoded = append(encoded, "\n]"...)
	file, err := os.Create(testdataPath(name))
	if err != nil {
		return fmt.Errorf("create the mainnet corpus %s: %w", name, err)
	}
	defer file.Close()
	writer, err := gzip.NewWriterLevel(file, gzip.BestCompression)
	if err != nil {
		return err
	}
	// No timestamp in the gzip header, so an unchanged corpus is byte-identical.
	writer.ModTime = time.Time{}
	if _, err := writer.Write(append(encoded, '\n')); err != nil {
		return fmt.Errorf("write the mainnet corpus %s: %w", name, err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("write the mainnet corpus %s: %w", name, err)
	}
	return file.Close()
}
