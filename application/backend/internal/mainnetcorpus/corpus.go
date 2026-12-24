// Package mainnetcorpus serves real mainnet node answers for the launch assets (Tron TRX and USDT; Ethereum ETH,
// USDT and USDC; BSC BNB, USDT and USDC) to the product's own clients, so tests run the product's parsers on them
// offline.
//
// The answers were recorded once, from PublicNode, drpc (traced blocks) and TronGrid; testdata/manifest.json names
// the blocks, transactions and holders they are about. The program that recorded them is in git history: restore it
// (evm_pick_test.go, tron_pick_test.go and this package) to add a chain or an answer.
package mainnetcorpus

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// Beside this file, so a test in any package finds the same corpus.
func testdataPath(name string) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "testdata", name)
}

var (
	corporaMu sync.Mutex
	corpora   = map[string]any{}
)

// The answers of one file by their call, decoded once in this process and never changed.
func openCorpus[E any](file string, key func(E) string) (map[string]E, error) {
	corporaMu.Lock()
	defer corporaMu.Unlock()
	if open, ok := corpora[file]; ok {
		return open.(map[string]E), nil
	}
	var recorded []E
	if err := readGzipJSON(file, &recorded); err != nil {
		return nil, err
	}
	answers := make(map[string]E, len(recorded))
	for _, answer := range recorded {
		answers[key(answer)] = answer
	}
	corpora[file] = answers
	return answers, nil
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
