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

// The api logs at INFO: a clean run, or a tick with nothing due, adds no line, which its heartbeat row records
// anyway; a failed or contended one keeps its line, and a DEBUG logger still shows every run.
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
	if logged := run(slog.LevelInfo, ErrNotDue); logged != "" {
		t.Fatalf("a tick with nothing due logged at INFO:\n%s", logged)
	}
	if logged := run(slog.LevelDebug, ErrNotDue); !strings.Contains(logged, `level=DEBUG msg="task not due"`) {
		t.Fatalf("a tick with nothing due at DEBUG:\n%s", logged)
	}
	if logged := run(slog.LevelInfo, ErrContended); !strings.Contains(logged, `level=INFO msg="task contended"`) {
		t.Fatalf("a run whose lane another holds at INFO:\n%s", logged)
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
