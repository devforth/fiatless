// Package schemahead embeds the shipped migrations; it sits at the module root because go:embed cannot use "..".
package schemahead

import (
	"embed"
	"strconv"
	"strings"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

var Version = highestEmbeddedVersion()

func highestEmbeddedVersion() uint64 {
	// go:embed guarantees at least one match at build time, so the error cannot occur.
	entries, _ := migrationFiles.ReadDir("migrations")
	var highest uint64
	for _, entry := range entries {
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			continue
		}
		version, err := strconv.ParseUint(prefix, 10, 64)
		if err != nil {
			continue
		}
		if version > highest {
			highest = version
		}
	}
	return highest
}
