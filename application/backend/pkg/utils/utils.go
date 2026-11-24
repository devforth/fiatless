package utils

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

func GetFunctionSelector(signature string) []byte {
	return crypto.Keccak256([]byte(signature))[:4]
}

// Encodes before writing the status, so an encode error leaves nothing on the wire; a later write error is log-only.
// Every time is written in UTC with Z: the driver scans in the host's zone, and one instant must read one way.
func RespondWithJSON(w http.ResponseWriter, code int, payload any) error {
	if value := reflect.ValueOf(payload); value.IsValid() {
		payload = inUTC(value).Interface()
	}
	buf, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, err = w.Write(buf)
	return err
}

var timeType = reflect.TypeFor[time.Time]()

// A copy of v with every time.Time it reaches in UTC; what holds no time is shared, and nothing of v changes.
// The fields encoding/json writes only; payloads are trees, never cycles.
// shortcut: a time behind an embedded pointer to an unexported struct keeps its zone; no payload embeds one.
func inUTC(v reflect.Value) reflect.Value {
	if !holdsTime(v.Type()) {
		return v
	}
	switch v.Kind() {
	case reflect.Struct:
		if v.Type() == timeType {
			return reflect.ValueOf(v.Interface().(time.Time).UTC())
		}
		copied := reflect.New(v.Type()).Elem()
		copied.Set(v)
		fieldsInUTC(copied)
		return copied
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		copied := reflect.New(v.Type().Elem())
		copied.Elem().Set(inUTC(v.Elem()))
		return copied
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		copied := reflect.New(v.Type()).Elem()
		copied.Set(inUTC(v.Elem()))
		return copied
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		copied := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := range v.Len() {
			copied.Index(i).Set(inUTC(v.Index(i)))
		}
		return copied
	case reflect.Array:
		copied := reflect.New(v.Type()).Elem()
		for i := range v.Len() {
			copied.Index(i).Set(inUTC(v.Index(i)))
		}
		return copied
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		copied := reflect.MakeMapWithSize(v.Type(), v.Len())
		for entry := v.MapRange(); entry.Next(); {
			copied.SetMapIndex(entry.Key(), inUTC(entry.Value()))
		}
		return copied
	}
	return v
}

// The addressable struct s with its written fields in UTC; an embedded unexported struct's exported fields are
// written as s's own, and settable through it.
func fieldsInUTC(s reflect.Value) {
	for i := range s.NumField() {
		switch field := s.Field(i); {
		case field.CanSet():
			field.Set(inUTC(field))
		case s.Type().Field(i).Anonymous && field.Kind() == reflect.Struct:
			fieldsInUTC(field)
		}
	}
}

var timeHolders sync.Map

// Whether a value of type t can reach a time.Time; an interface can hold anything.
func holdsTime(t reflect.Type) bool {
	if known, ok := timeHolders.Load(t); ok {
		return known.(bool)
	}
	held := reachesTime(t, map[reflect.Type]bool{})
	timeHolders.Store(t, held)
	return held
}

func reachesTime(t reflect.Type, seen map[reflect.Type]bool) bool {
	if t == timeType || t.Kind() == reflect.Interface {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		return reachesTime(t.Elem(), seen)
	case reflect.Struct:
		for field := range t.Fields() {
			written := field.IsExported() || field.Anonymous && field.Type.Kind() == reflect.Struct
			if written && reachesTime(field.Type, seen) {
				return true
			}
		}
	}
	return false
}
