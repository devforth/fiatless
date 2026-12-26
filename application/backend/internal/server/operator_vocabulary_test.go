package server

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// One vocabulary on every operator door: a network is network_id, an asset asset_id, who acted by and when at.
func TestTheOperatorSpecSpeaksOneVocabulary(t *testing.T) {
	raw, err := os.ReadFile(operatorAPIPath)
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	// A fact's own time, not an act's: no person stands beside it.
	facts := []string{
		"RateProviderStatus.last_attempt_at", "RateProviderStatus.last_success_at", "RateProviderStatus.next_poll_at",
		"RateObservation.source_updated_at", "RateObservation.received_at", "TreasuryCustody.read_at",
		"LeftAtTheOldTreasury.read_at", "Sweep.created_at", "Sweep.completed_at", "SweepAssets.last_sweep_at",
		"SweepAsset.updated_at", "BitcoinFlow.observed_at", "ClearedHalt.halted_at",
	}
	// The transactions that did not pay a payout, not who acted.
	facts = append(facts, "FailPayoutRequest.not_paid_by", "RejectPayoutRequest.not_paid_by")
	var leaks []string
	for path := range spec["paths"].(map[string]any) {
		for _, old := range []string{"/blockchains", "/tokens/", "{blockchain_id}", "{chain_asset_id}"} {
			if strings.Contains(path, old) {
				leaks = append(leaks, "path "+path)
			}
		}
	}
	names := operatorSpecNames(spec, nil)
	for _, named := range names {
		_, name, _ := strings.Cut(named, ".")
		switch {
		case name == "chain_asset_id" || name == "blockchain_id":
			leaks = append(leaks, named)
		case (strings.HasSuffix(name, "_at") || strings.HasSuffix(name, "_by")) && !slices.Contains(facts, named):
			leaks = append(leaks, named)
		}
	}
	if len(names) < 500 || !slices.Contains(names, "ReboundTreasury.by") || !slices.Contains(names, "AssetIDPath.asset_id") {
		t.Fatalf("read %d names from %s; the walk stopped seeing the spec", len(names), operatorAPIPath)
	}
	if len(leaks) > 0 {
		slices.Sort(leaks)
		t.Fatalf("the operator spec keeps old names (chain_asset_id is asset_id, blockchain_id network_id, who acted "+
			"by and when at; pin a fact's own time here): %s", strings.Join(slices.Compact(leaks), ", "))
	}
}

// Every property, required member and parameter name, as "<schema, parameter or path>.<name>".
func operatorSpecNames(node any, pointer []string) []string {
	where := ""
	switch {
	case len(pointer) >= 3 && pointer[0] == "components":
		where = pointer[2]
	case len(pointer) >= 2 && pointer[0] == "paths":
		where = pointer[1]
	}
	var names []string
	switch node := node.(type) {
	case map[string]any:
		if properties, ok := node["properties"].(map[string]any); ok {
			for name := range properties {
				names = append(names, where+"."+name)
			}
		}
		if required, ok := node["required"].([]any); ok {
			for _, name := range required {
				names = append(names, fmt.Sprint(where, ".", name))
			}
		}
		if name, ok := node["name"].(string); ok && node["in"] != nil {
			names = append(names, where+"."+name)
		}
		for key, child := range node {
			names = append(names, operatorSpecNames(child, append(slices.Clip(pointer), key))...)
		}
	case []any:
		for _, child := range node {
			names = append(names, operatorSpecNames(child, pointer)...)
		}
	}
	return names
}
