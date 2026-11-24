package client

import (
	"fmt"
	"runtime/debug"
	"testing"
)

// solana-go decodes every RPC result with goccy/go-json. Before v0.11.0 its type-indexed decoder cache was locked only in
// -race builds, so concurrent first decodes of one type tore the cached decoder and panicked with a nil receiver; a
// -race run can never show it.
func TestTheDecoderSolanaGoUsesLocksItsTypeCache(t *testing.T) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("this test binary carries no build information")
	}
	for _, module := range info.Deps {
		if module.Path != "github.com/goccy/go-json" {
			continue
		}
		if module.Replace != nil {
			module = module.Replace
		}
		var major, minor, patch int
		if _, err := fmt.Sscanf(module.Version, "v%d.%d.%d", &major, &minor, &patch); err != nil {
			t.Fatalf("goccy/go-json version %q: %v", module.Version, err)
		}
		if major == 0 && minor < 11 {
			t.Fatalf("goccy/go-json %s caches decoders without a lock outside -race builds: concurrent first "+
				"decodes of a Solana answer can panic; use v0.11.0 or later", module.Version)
		}
		return
	}
	t.Fatal("goccy/go-json is not linked into this binary: check what solana-go decodes with now")
}
