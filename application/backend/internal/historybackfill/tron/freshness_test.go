package tron

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

type freshnessNode struct {
	account    *core.Account
	accountErr error
	floorTime  int64
}

func (n freshnessNode) GetAccount(context.Context, *core.Account, ...grpc.CallOption) (*core.Account, error) {
	return n.account, n.accountErr
}

func (n freshnessNode) GetBlockByNum(_ context.Context, number int64) (*api.BlockExtention, error) {
	return &api.BlockExtention{BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{
		Number: number, Timestamp: n.floorTime,
	}}}, nil
}

const (
	freshnessAddress = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	floorBlock       = 1_000
	floorTime        = 1_700_000_000_000
)

func TestATronAddressIsFreshOnlyWhenNotActivatedAtItsFloor(t *testing.T) {
	t.Parallel()
	activated := func(createTime int64) *core.Account {
		return &core.Account{Address: []byte{0x41, 1}, CreateTime: createTime}
	}
	for _, tc := range []struct {
		name    string
		account *core.Account
		want    string
	}{
		{"never activated", &core.Account{}, ""},
		// A first deposit in the block after the floor stamps the floor block's own time.
		{"activated by a deposit right after the floor", activated(floorTime), ""},
		{"activated later", activated(floorTime + 3_000), ""},
		{"activated one block before the floor", activated(floorTime - 3_000), historybackfill.UsedBeforeCode},
		{"a genesis account", activated(0), historybackfill.UsedBeforeCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe, err := NewFreshness(freshnessNode{account: tc.account, floorTime: floorTime},
				freshnessNode{floorTime: floorTime})
			if err != nil {
				t.Fatal(err)
			}
			assertVerdict(t, probe.Fresh(context.Background(), freshnessAddress, floorBlock), tc.want)
		})
	}
}

func TestATronNodeThatCannotAnswerIsWaitedOut(t *testing.T) {
	t.Parallel()
	probe, err := NewFreshness(freshnessNode{accountErr: errors.New("unavailable")}, freshnessNode{})
	if err != nil {
		t.Fatal(err)
	}
	var safe *historybackfill.SafeError
	if err := probe.Fresh(context.Background(), freshnessAddress, floorBlock); !errors.As(err, &safe) ||
		!safe.Retryable || !safe.BackPressure {
		t.Fatalf("an unanswered probe = %v, want a wait that spends nothing", err)
	}
}

func assertVerdict(t *testing.T, err error, want string) {
	t.Helper()
	if want == "" {
		if err != nil {
			t.Fatalf("probe = %v, want fresh", err)
		}
		return
	}
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != want || safe.Retryable {
		t.Fatalf("probe = %v, want the permanent verdict %s", err, want)
	}
}
