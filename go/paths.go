package velox

import (
	"encoding"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
)

// PathsOf returns selective sync paths for the JSON fields of a struct or
// pointer to a struct, in declaration order. It follows struct pointers even
// when nil, promotes untagged embedded structs and skips recursive references.
// Collections and fields with custom JSON or text decoders are selected whole.
//
// Non-struct roots and structs without leaves return nil. An empty Client.Paths
// selects the whole document. Use Client.PathsFromType to reject empty selections.
func PathsOf(v any) []string {
	var paths []string
	var walk func(reflect.Type, string, []reflect.Type)
	walk = func(t reflect.Type, prefix string, parents []reflect.Type) {
		if t == nil || slices.Contains(parents, t) {
			return
		}
		parents = append(parents, t)
		if t.Kind() == reflect.Pointer {
			walk(t.Elem(), prefix, parents)
			return
		}
		if t.Kind() != reflect.Struct || reflect.PointerTo(t).Implements(reflect.TypeFor[json.Unmarshaler]()) ||
			reflect.PointerTo(t).Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) {
			if prefix != "" {
				paths = append(paths, prefix)
			}
			return
		}
		for f := range t.Fields() {
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			embedded := f.Anonymous && ft.Kind() == reflect.Struct
			if !f.IsExported() && !embedded {
				continue
			}
			if embedded && name == "" {
				walk(f.Type, prefix, parents)
				continue
			}
			if name == "" {
				name = f.Name
			}
			walk(f.Type, appendSyncKey(prefix, name), parents)
		}
	}
	walk(reflect.TypeOf(v), "", nil)
	return paths
}

func appendSyncKey(prefix, key string) string {
	if syncNameLen(key) != len(key) {
		quoted, _ := json.Marshal(key)
		return prefix + "[" + string(quoted) + "]"
	}
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}
