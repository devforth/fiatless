package tasks

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// The api logs at INFO: a clean run adds no line, which its heartbeat row records anyway; a failed one keeps its line,
// and a DEBUG logger still shows every run.
func TestAtInfoOnlyARunThatWentWrongIsLogged(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	run := func(level slog.Level, err error) string {
		logs.Reset()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: level})))
		runOnce(context.Background(), nil, Task{Name: "LogLane", Timeout: time.Minute,
			Do: func(context.Context) error { return err }})
		return logs.String()
	}
	if logged := run(slog.LevelInfo, nil); logged != "" {
		t.Fatalf("a clean run logged at INFO:\n%s", logged)
	}
	failed := run(slog.LevelInfo, errors.New("node refused"))
	if !strings.Contains(failed, `level=ERROR msg="task failed"`) || strings.Contains(failed, "task starting") {
		t.Fatalf("a failed run at INFO:\n%s", failed)
	}
	if logged := run(slog.LevelDebug, nil); !strings.Contains(logged, `level=DEBUG msg="task starting"`) ||
		!strings.Contains(logged, `level=DEBUG msg="task completed"`) {
		t.Fatalf("a clean run at DEBUG:\n%s", logged)
	}
}
