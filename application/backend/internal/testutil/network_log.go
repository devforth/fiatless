package testutil

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// The lanes log through slog's default in tests. One routing handler serves the whole test binary: a record goes to
// every test whose network it names, so tests that read the log run in parallel.
var (
	logStreamsMu sync.Mutex
	logStreams   = map[uuid.UUID][]*syncBuffer{}
	routeLogs    sync.Once
)

// What the lanes logged naming network: as network_id, blockchain_id or one of network_ids. The first call routes
// slog's default; every record still reaches stderr, never through slog's own default handler, which writes through
// the log package that SetDefault points back at this one.
func CaptureNetworkLog(t *testing.T, network uuid.UUID) *syncBuffer {
	t.Helper()
	routeLogs.Do(func() { slog.SetDefault(slog.New(logRouter{beside: slog.NewTextHandler(os.Stderr, nil)})) })
	buffer := &syncBuffer{}
	logStreamsMu.Lock()
	logStreams[network] = append(logStreams[network], buffer)
	logStreamsMu.Unlock()
	t.Cleanup(func() {
		logStreamsMu.Lock()
		defer logStreamsMu.Unlock()
		logStreams[network] = slices.DeleteFunc(logStreams[network], func(stream *syncBuffer) bool { return stream == buffer })
	})
	return buffer
}

type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

type logRouter struct {
	attrs  []slog.Attr
	beside slog.Handler
}

func (logRouter) Enabled(context.Context, slog.Level) bool { return true }

func (r logRouter) WithGroup(string) slog.Handler { return r }

func (r logRouter) WithAttrs(attrs []slog.Attr) slog.Handler {
	return logRouter{attrs: append(slices.Clone(r.attrs), attrs...), beside: r.beside.WithAttrs(attrs)}
}

// Text, as slog's text handler writes it, to each stream of a network the record names.
func (r logRouter) Handle(ctx context.Context, record slog.Record) error {
	if r.beside.Enabled(ctx, record.Level) {
		_ = r.beside.Handle(ctx, record.Clone())
	}
	var named []uuid.UUID
	collect := func(attr slog.Attr) bool {
		switch attr.Key {
		case "network_id", "blockchain_id", "network_ids":
			named = append(named, uuidsOf(attr.Value.Any())...)
		}
		return true
	}
	for _, attr := range r.attrs {
		collect(attr)
	}
	record.Attrs(collect)
	var line bytes.Buffer
	if err := slog.NewTextHandler(&line, nil).WithAttrs(r.attrs).Handle(ctx, record); err != nil {
		return err
	}
	logStreamsMu.Lock()
	defer logStreamsMu.Unlock()
	for _, id := range named {
		for _, stream := range logStreams[id] {
			_, _ = stream.Write(line.Bytes())
		}
	}
	return nil
}

func uuidsOf(value any) []uuid.UUID {
	switch value := value.(type) {
	case uuid.UUID:
		return []uuid.UUID{value}
	case []uuid.UUID:
		return value
	case fmt.Stringer:
		if id, err := uuid.Parse(value.String()); err == nil {
			return []uuid.UUID{id}
		}
	case string:
		if id, err := uuid.Parse(value); err == nil {
			return []uuid.UUID{id}
		}
	}
	return nil
}
