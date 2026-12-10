package mainnetcorpus

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	flag.Parse()
	recordLive = os.Getenv(RecordVariable) == "1"
	// Tests share a chain's file, so recording some of them would drop the answers the others replay.
	if recordLive && (flag.Lookup("test.run").Value.String() != "" || flag.Lookup("test.skip").Value.String() != "") {
		fmt.Fprintln(os.Stderr, "record the whole package: a recording replaces every answer")
		os.Exit(2)
	}
	code := m.Run()
	// Kept even when a test fails: a mismatch is what the corpus exists to show.
	if recordLive {
		if err := errors.Join(saveCorpora(), saveManifest()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	os.Exit(code)
}
