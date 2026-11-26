// Package schemahead embeds the shipped migrations; it sits at the module root because go:embed cannot use "..".
package schemahead

import (
	"embed"
	"io/fs"
	"strconv"
	"strings"
)

// The whole directory, its definitions/ too once there are any; all: keeps a name that starts with _ or a dot.
//
//go:embed all:migrations
var migrationFiles embed.FS

// The migrations directory as fiatless migrate applies it; fs.Sub refuses only an invalid name.
var Migrations, _ = fs.Sub(migrationFiles, "migrations")

// The highest versioned migration: what /readyz requires schema_migrations to hold.
var Version = highestEmbeddedVersion()

func highestEmbeddedVersion() uint64 {
	// go:embed guarantees the directory at build time, so the error cannot occur.
	entries, _ := fs.ReadDir(Migrations, ".")
	var highest uint64
	for _, entry := range entries {
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok || entry.IsDir() {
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
