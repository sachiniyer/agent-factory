package daemon

// The JSON field reflection behind the route catalog's request_fields and
// RequestFieldPaths (httproutes.go).

import (
	"encoding/json"
	"reflect"
	"strings"
	"time"
)

// maxRequestNestDepth bounds the recursive walk. Request payloads are shallow;
// this only stops a self-referential type from looping.
const maxRequestNestDepth = 3

// jsonFieldPaths returns a request struct's JSON field paths in declaration
// order, descending into struct-typed fields and joining with ".".
//
// Slices and maps are NOT descended: their element shape is a separate question
// from "what keys does this body take", and rendering `tasks[].id` in a
// reference that has no array syntax elsewhere would invent notation. Pointers
// are followed, since a *T body field is the same object shape as T.
func jsonFieldPaths(t reflect.Type, depth int) []string {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct || depth > maxRequestNestDepth {
		return nil
	}
	var paths []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, ok := jsonFieldName(f)
		if !ok {
			continue
		}
		paths = append(paths, name)

		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() != reflect.Struct || isOpaqueJSONStruct(ft) {
			continue
		}
		for _, nested := range jsonFieldPaths(ft, depth+1) {
			paths = append(paths, name+"."+nested)
		}
	}
	return paths
}

// jsonFieldName is f's JSON key; ok is false for a field encoding/json skips
// (unexported, or tagged "-").
func jsonFieldName(f reflect.StructField) (name string, ok bool) {
	if f.PkgPath != "" {
		return "", false
	}
	name = strings.Split(f.Tag.Get("json"), ",")[0]
	if name == "-" {
		return "", false
	}
	if name == "" {
		name = f.Name
	}
	return name, true
}

// isOpaqueJSONStruct reports structs that marshal as a single value despite being
// structs, so their internals are not keys a caller sets. time.Time is the one
// that matters here; anything implementing json.Marshaler is treated the same,
// because whatever it emits is not its field layout.
func isOpaqueJSONStruct(t reflect.Type) bool {
	if t == reflect.TypeOf(time.Time{}) {
		return true
	}
	marshaler := reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	return t.Implements(marshaler) || reflect.PointerTo(t).Implements(marshaler)
}

// jsonFields returns the JSON body field names of an RPC request struct in
// declaration order, deriving the catalog's request_fields straight from the
// wire structs so they can never drift from what the server decodes. Unexported
// fields (net/rpc's gob and encoding/json both skip them) and json:"-" fields
// are omitted.
func jsonFields(t reflect.Type) []string {
	if t == nil {
		return nil
	}
	var fields []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, ok := jsonFieldName(f)
		if !ok {
			continue
		}
		fields = append(fields, name)
	}
	return fields
}
