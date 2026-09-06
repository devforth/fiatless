package app

import (
	"net/http"
	"testing"
	"time"

	"fiatless/internal/config"
)

func TestRatesTaskIsOptInAndOptional(t *testing.T) {
	if buildRatesTask(nil, config.RatesConfig{}) != nil {
		t.Fatal("disabled rate collection scheduled a task")
	}
	task := buildRatesTask(nil, config.RatesConfig{Enabled: true})
	if task == nil || !task.Optional || task.CycleDelay == nil || *task.CycleDelay != time.Minute || task.Do == nil {
		t.Fatalf("unexpected rate task: %#v", task)
	}
	client := rateHTTPClient(1)
	if client.Timeout <= 0 || client.Transport == nil || client.CheckRedirect == nil {
		t.Fatal("rate HTTP client lacks outbound safeguards")
	}
	if err := client.CheckRedirect(&http.Request{}, nil); err == nil {
		t.Fatal("rate HTTP client accepted a redirect")
	}
}
