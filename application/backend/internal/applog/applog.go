// Package applog owns the process-wide structured logger (log/slog).
//
// One logger is configured once at startup via Init and read everywhere through
// L(). Using a package accessor — rather than threading a *slog.Logger through
// every constructor — is the deliberate tradeoff documented in the error-handling
// plan: it keeps the logger out of ~50 handler/constructor signatures while still
// giving a single, swappable sink. The stored pointer is swapped atomically so
// Init and L() are safe to call from different goroutines.
package applog

import (
	"log/slog"
	"os"
	"sync/atomic"
)

var current atomic.Pointer[slog.Logger]

// Init configures the process-wide logger. A dev environment gets a
// human-readable text handler on stderr; otherwise structured JSON on stdout.
// Call once during startup, before the first L().
func Init(dev bool, level slog.Level) {
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	if dev {
		h = slog.NewTextHandler(os.Stderr, opts)
	} else {
		h = slog.NewJSONHandler(os.Stdout, opts)
	}
	logger := slog.New(h)
	current.Store(logger)
	// Mirror onto the stdlib default so library code under pkg/ — which must not
	// import internal/ — can use the top-level slog.* funcs and still land in the
	// same configured sink.
	slog.SetDefault(logger)
}

// L returns the configured logger, falling back to slog.Default() if Init has
// not run yet (e.g. in tests that never call it).
func L() *slog.Logger {
	if l := current.Load(); l != nil {
		return l
	}
	return slog.Default()
}
