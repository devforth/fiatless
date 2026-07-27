package historybackfill

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
)

// Registry is immutable after construction. The full key, including provider
// and stream, is required for lookup so a configured network never
// accidentally claims another provider's durable row.
type Registry struct {
	adapters map[AdapterKey]Adapter
	keys     []AdapterKey
}

func NewRegistry(adapters ...Adapter) (*Registry, error) {
	registry := &Registry{adapters: make(map[AdapterKey]Adapter, len(adapters))}
	for _, adapter := range adapters {
		if interfaceIsNil(adapter) {
			return nil, errors.New("history backfill registry contains nil adapter")
		}
		key := adapter.Key()
		if err := key.validate(); err != nil {
			return nil, err
		}
		if _, exists := registry.adapters[key]; exists {
			return nil, fmt.Errorf("duplicate history backfill adapter %s", key)
		}
		registry.adapters[key] = adapter
		registry.keys = append(registry.keys, key)
	}
	sort.Slice(registry.keys, func(i, j int) bool {
		left, right := registry.keys[i], registry.keys[j]
		if left.BlockchainID != right.BlockchainID {
			return left.BlockchainID.String() < right.BlockchainID.String()
		}
		if left.Provider != right.Provider {
			return left.Provider < right.Provider
		}
		return left.Stream < right.Stream
	})
	return registry, nil
}

func interfaceIsNil(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func (r *Registry) Adapter(key AdapterKey) (Adapter, bool) {
	if r == nil {
		return nil, false
	}
	adapter, ok := r.adapters[key]
	return adapter, ok
}

// Keys returns a copy so callers cannot mutate claim capabilities after
// startup.
func (r *Registry) Keys() []AdapterKey {
	if r == nil {
		return nil
	}
	return append([]AdapterKey(nil), r.keys...)
}
