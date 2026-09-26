package app

import (
	"context"
	"strings"
	"testing"
)

func TestNewRejectsNilConfig(t *testing.T) {
	_, err := New(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "config is required") {
		t.Fatalf("New(nil) error = %v, want required config error", err)
	}
}
