package app

import (
	"context"
	"strings"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/testutil"
)

// The api does not start on a database whose functions, views or triggers are not the ones it ships, and names them;
// one it does not ship is named in its log and starts nothing less.
func TestAStartRefusesADatabaseWhoseDefinitionsAreNotThisBinarys(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	const function, trigger = "functions/validate_new_history_backfill_job_asset.sql",
		"triggers/history_backfill_job_assets_validate_accepted.sql"
	for _, testCase := range []struct {
		name    string
		edit    func(map[string]string)
		refused string
		logged  string
	}{
		{name: "one of another text", edit: func(recorded map[string]string) { recorded[function] = "edited" },
			refused: "another text: " + function},
		{name: "one missing", edit: func(recorded map[string]string) { delete(recorded, trigger) },
			refused: "missing: " + trigger},
		{name: "one not shipped", edit: func(recorded map[string]string) { recorded["functions/retired.sql"] = "x" },
			logged: "functions/retired.sql"},
		{name: "the shipped ones", edit: func(map[string]string) {}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			testutil.InstallSchemaDefinitions(t, admin, testCase.edit)
			cfg, err := config.LoadConfig()
			if err != nil {
				t.Fatalf("load the configuration: %v", err)
			}
			output := captureProcessOutput(t)
			application, err := New(context.Background(), cfg)
			output.restoreStreams()
			if err == nil {
				_ = application.Scheduler.Shutdown()
			}
			switch {
			case testCase.refused == "" && err != nil:
				t.Fatalf("app.New: %v", err)
			case testCase.refused != "" && (err == nil || !strings.Contains(err.Error(), testCase.refused)):
				t.Fatalf("app.New = %v, want a refusal naming %q", err, testCase.refused)
			case testCase.logged != "" && !strings.Contains(output.read(), testCase.logged):
				t.Fatalf("the start log does not name %s:\n%s", testCase.logged, output.read())
			}
		})
	}
}
