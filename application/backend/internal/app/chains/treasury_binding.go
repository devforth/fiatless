package chains

import (
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
)

func (s seedSetting) settings() string {
	if s.passphraseSetting == "" {
		return s.setting
	}
	return s.setting + " and " + s.passphraseSetting
}

// Every halt the composed networks hold, read on each call: the banner, the re-bind door and the alert follow it.
func CollectTreasuryHalts(enabled []Chain) []provisioning.TreasuryHalt {
	var halts []provisioning.TreasuryHalt
	for _, chain := range enabled {
		if reporter, ok := chain.(TreasuryHaltReporter); ok {
			halts = append(halts, reporter.TreasuryHalts()...)
		}
	}
	return halts
}
