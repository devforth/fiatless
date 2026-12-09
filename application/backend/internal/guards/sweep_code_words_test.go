package guards

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every code a sweep ends or waits with, as the lanes declare it, reads in the console's words, never as a raw string.
func TestEverySweepCodeHasTheConsolesWords(t *testing.T) {
	sources, err := filepath.Glob(filepath.Join("..", "*outbound", "sweep*.go"))
	if err != nil {
		t.Fatal(err)
	}
	sources = append(sources, filepath.Join("..", "outbound", "gas_top_up.go"),
		filepath.Join("..", "outbound", "deposit_key.go"), filepath.Join("..", "outbound", "claim.go"))
	// A lane's own code, or the core's codes for a sweep alone.
	declared := regexp.MustCompile(`(?m)^\s*(?:const\s+)?(\w+)Code\s*=\s*"([a-z_]+)"`)
	codes := map[string]string{}
	for _, source := range sources {
		if strings.HasSuffix(source, "_test.go") {
			continue
		}
		text, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range declared.FindAllStringSubmatch(string(text), -1) {
			if filepath.Base(source) != "claim.go" || strings.HasPrefix(match[1], "Sweep") {
				codes[match[2]] = source
			}
		}
	}
	console, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "custom", "shared", "sweeps.ts"))
	if err != nil {
		t.Fatal(err)
	}
	_, table, _ := strings.Cut(string(console), "const SWEEP_CODES: Record<string, string> = {")
	table, _, _ = strings.Cut(table, "\n};")
	worded := map[string]bool{}
	for _, match := range regexp.MustCompile(`(?m)^\s+([a-z_]+): "`).FindAllStringSubmatch(table, -1) {
		worded[match[1]] = true
	}
	if len(codes) < 10 || len(worded) < 10 || codes["sweep_not_admitted"] == "" {
		t.Fatalf("read %d sweep codes and %d console words; the walk stopped seeing them", len(codes), len(worded))
	}
	for code, source := range codes {
		if !worded[code] {
			t.Errorf("%s declares the sweep code %s, which custom/shared/sweeps.ts SWEEP_CODES does not word", source, code)
		}
	}
}
