package chains

import (
	"context"
	"reflect"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The customer addresses' balance checks draw on their own share of the credits; nothing else does.
func TestTheBalanceCheckTaskDrawsOnItsOwnShare(t *testing.T) {
	t.Parallel()
	marked := false
	_ = balanceChecks(tasks.Task{Do: func(ctx context.Context) error {
		marked = credits.BalanceChecked(ctx)
		return nil
	}}).Do(context.Background())
	if !marked {
		t.Fatal("a task balanceChecks wraps ran without the balance checks' mark")
	}

	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node, _ := planNode(t, nil)
	chain, err := provisionTronChain(t, db, node, map[string]string{"TRONSCAN_BASE_URL": emptyTronscan(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = chain.Close() })
	reconciliation := depositrecon.TaskName(chain.bundle.NetworkID())
	// Every closure balanceChecks makes runs one function: a task whose Do is that function is marked.
	wrapped := reflect.ValueOf(balanceChecks(tasks.Task{Do: func(context.Context) error { return nil }}).Do).Pointer()
	found := false
	for _, task := range chain.Tasks() {
		check := reflect.ValueOf(task.Do).Pointer() == wrapped
		if check != (task.Name == reconciliation) {
			t.Errorf("task %s draws on the balance checks' share = %t", task.Name, check)
		}
		found = found || check
	}
	if !found {
		t.Fatalf("no %s task composed", reconciliation)
	}
}
