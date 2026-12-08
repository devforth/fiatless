package main

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The api holds the seeds, so not even a process of its own user reads its environment; a command keeps the default,
// so an operator can still take its core dump.
func TestOnlyTheAPIHidesItsEnvironmentFromItsOwnUser(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every process's environment")
	}
	// A database that takes the connection and never answers holds each process past its start. A short path: a
	// socket's is at most 107 bytes.
	dir, err := os.MkdirTemp("", "pg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, ".s.PGSQL.5432"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	connected := make(chan net.Conn, 1)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connected <- conn
		}
	}()

	for _, run := range []struct {
		name   string
		args   []string
		hidden bool
	}{{"the api", nil, true}, {"a command", []string{"recovery-status"}, false}} {
		child := exec.Command(os.Args[0], run.args...)
		child.Env = []string{childEnv + "=1", "PATH=" + os.Getenv("PATH"), "MODE=testnet", "PORT=0",
			"API_AUTH_KEYS_JSON=" + apiKeys(), "WEBHOOK_SIGNING_KEY=" + strings.Repeat("A", 43),
			"DATABASE_DSN=host=" + dir + " user=fiatless_runtime dbname=fiatless"}
		output := &lockedBuffer{}
		child.Stdout, child.Stderr = output, output
		if err := child.Start(); err != nil {
			t.Fatalf("start %s: %v", run.name, err)
		}
		exited := make(chan error, 1)
		go func() { exited <- child.Wait() }()
		select {
		case conn := <-connected:
			_, err = os.ReadFile("/proc/" + strconv.Itoa(child.Process.Pid) + "/environ")
			_ = conn.Close()
		case err := <-exited:
			t.Fatalf("%s exited before it reached its database: %v\n%s", run.name, err, output)
		case <-time.After(60 * time.Second):
			t.Fatalf("%s did not reach its database within 60s:\n%s", run.name, output)
		}
		_ = child.Process.Kill()
		<-exited
		if hidden := errors.Is(err, fs.ErrPermission); hidden != run.hidden || (!hidden && err != nil) {
			t.Errorf("%s: its own user reading its environment got %v, want it hidden %t", run.name, err, run.hidden)
		}
	}
}
