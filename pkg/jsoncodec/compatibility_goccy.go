//go:build !jsoncodec_stdlib

package jsoncodec

import (
	"encoding"
	stdjson "encoding/json"
	"reflect"
	"strings"
	"sync"
)

type codecType struct {
	typ    reflect.Type
	encode bool
}

var compatibleTypes sync.Map

// Custom callbacks must run once, on the caller's actual value. Interface
// values may hide such callbacks when encoding, so they retain stdlib too.
func compatibleType(typ reflect.Type, encode bool) bool {
	key := codecType{typ, encode}
	if result, ok := compatibleTypes.Load(key); ok {
		compatible, _ := result.(bool)
		return compatible
	}
	result := compatibleTypeWalk(typ, encode, make(map[reflect.Type]bool))
	compatibleTypes.Store(key, result)
	return result
}

func compatibleTypeWalk(typ reflect.Type, encode bool, seen map[reflect.Type]bool) bool {
	if typ == reflect.TypeFor[stdjson.RawMessage]() || typ == reflect.TypeFor[stdjson.Number]() {
		return true
	}
	if seen[typ] {
		return true
	}
	seen[typ] = true
	methods := []reflect.Type{reflect.TypeFor[stdjson.Unmarshaler](), reflect.TypeFor[encoding.TextUnmarshaler]()}
	if encode {
		methods = []reflect.Type{reflect.TypeFor[stdjson.Marshaler](), reflect.TypeFor[encoding.TextMarshaler]()}
	}
	for _, method := range methods {
		if typ.Implements(method) || reflect.PointerTo(typ).Implements(method) {
			return false
		}
	}
	switch typ.Kind() {
	case reflect.Interface:
		return !encode
	case reflect.Pointer, reflect.Slice, reflect.Array:
		return compatibleTypeWalk(typ.Elem(), encode, seen)
	case reflect.Map:
		switch typ.Key().Kind() {
		case reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		default:
			return false
		}
		return compatibleTypeWalk(typ.Key(), encode, seen) && compatibleTypeWalk(typ.Elem(), encode, seen)
	case reflect.Struct:
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			if field.Tag.Get("json") == "-" || field.PkgPath != "" && !field.Anonymous {
				continue
			}
			for _, option := range strings.Split(field.Tag.Get("json"), ",")[1:] {
				if option == "string" {
					return false
				}
			}
			if !compatibleTypeWalk(field.Type, encode, seen) {
				return false
			}
		}
	}
	return true
}
