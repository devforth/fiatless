// Package schemahead embeds the migration source this binary was built from,
// so a caller can learn the schema version this binary expects without
// touching a filesystem path that might not be there, might be stale, or
// might belong to a different migration stream than the one baked into the
// image -- exactly the gap between the pinned api-runtime image and an
// operator-mounted FIATLESS_MIGRATIONS_DIR (see
// application/deploy/production/compose.yml) that this package closes.
//
// go:embed cannot reach outside the directory of the file that declares it --
// a pattern containing ".." is a compile error -- so this file lives at the
// module root, the one directory that is both inside the module and an
// ancestor of migrations/.
package schemahead

import (
	"embed"
	"strconv"
	"strings"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Version is the highest migration version embedded in this binary, computed
// once from the embedded filenames. A name that doesn't start with digits
// followed by an underscore -- CHECKSUMS.txt today, anything else added later
// -- is skipped rather than treated as an error.
var Version = highestEmbeddedVersion()

func highestEmbeddedVersion() uint64 {
	// The embed pattern above requires at least one match at build time, so a
	// binary that built at all has entries here; the error is deliberately
	// ignored rather than panicking on a condition the compiler already rules
	// out.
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
