package chains

import (
	"reflect"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/config"

	"github.com/google/uuid"
)

type runtimeNetworkFixture struct {
	static  []uuid.UUID
	runtime []uuid.UUID
}

func (f runtimeNetworkFixture) Name() string                       { return "runtime-network-fixture" }
func (f runtimeNetworkFixture) Config() any                        { return nil }
func (f runtimeNetworkFixture) ApplyProcessMode(config.Mode) error { return nil }
func (f runtimeNetworkFixture) BlockchainIDs() []uuid.UUID         { return f.static }
func (f runtimeNetworkFixture) Init(Deps) (bool, error)            { return true, nil }
func (f runtimeNetworkFixture) RuntimeBlockchainIDs() []uuid.UUID {
	return f.runtime
}

type staticNetworkFixture struct{ ids []uuid.UUID }

func (f staticNetworkFixture) Name() string                       { return "static-network-fixture" }
func (f staticNetworkFixture) Config() any                        { return nil }
func (f staticNetworkFixture) ApplyProcessMode(config.Mode) error { return nil }
func (f staticNetworkFixture) BlockchainIDs() []uuid.UUID         { return f.ids }
func (f staticNetworkFixture) Init(Deps) (bool, error)            { return true, nil }

func TestEnabledBlockchainIDsUsesInitializedRuntimeSet(t *testing.T) {
	t.Parallel()
	staticOnly := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	runtimeA := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	runtimeB := uuid.MustParse("30000000-0000-0000-0000-000000000003")

	got := EnabledBlockchainIDs([]Chain{
		runtimeNetworkFixture{
			static:  []uuid.UUID{staticOnly},
			runtime: []uuid.UUID{runtimeB, uuid.Nil, runtimeA},
		},
		staticNetworkFixture{ids: []uuid.UUID{runtimeB}},
	})
	want := []uuid.UUID{runtimeA, runtimeB}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("enabled network IDs = %v, want %v", got, want)
	}
}

var _ Chain = runtimeNetworkFixture{}
var _ RuntimeNetworkProvider = runtimeNetworkFixture{}
var _ Chain = staticNetworkFixture{}
