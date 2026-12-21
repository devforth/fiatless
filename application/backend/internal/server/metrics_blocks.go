package server

import "github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

// Each network's blocks as its last prune in this process found them (scan.Retained); none before its first run.
func collectRetainedBlocks() []metricsSample {
	retained := scan.Retained()
	samples := make([]metricsSample, 0, 3*len(retained))
	for network, blocks := range retained {
		label := func() map[string]string { return map[string]string{"network_id": network.String()} }
		samples = append(samples, metricsSample{
			name: "fiatless_chain_blocks", kind: "gauge", value: float64(blocks.Held), labels: label(),
			help: "Blocks the network holds: its window, the blocks from its safe and finalized tags up, and the " +
				"older ones a stored row names.",
		}, metricsSample{
			name: "fiatless_chain_blocks_referenced", kind: "gauge", value: float64(blocks.Referenced), labels: label(),
			help: "Blocks below the network's window kept because a stored row names them, as the prune last " +
				"counted them.",
		}, metricsSample{
			name: "fiatless_chain_blocks_window", kind: "gauge", value: float64(blocks.Window), labels: label(),
			help: "The newest blocks the network keeps whatever names them: twice its deepest rewind plus its " +
				"confirmations, at least 256.",
		})
	}
	return samples
}
