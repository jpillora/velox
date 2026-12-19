package velox

import (
	"bytes"
	"encoding/json"
	"sync"
)

// A nil child selects the entire subtree. String and integer edges distinguish
// object keys from array indices, including ["0"] versus [0].
type pathTree map[any]pathTree

func compilePaths(paths [][]any) pathTree {
	root := pathTree{}
	for _, parts := range paths {
		node := root
		for i, key := range parts {
			child, found := node[key]
			if i == len(parts)-1 || (found && child == nil) {
				node[key] = nil
				break
			}
			if !found {
				child = pathTree{}
				node[key] = child
			}
			node = child
		}
	}
	return root
}

// project walks only selected Merkle branches. Within an opaque leaf, decode
// each shared container once, preserving numbers and explicit nulls as raw JSON.
// nil means missing, so empty intermediate containers are omitted.
func (tree pathTree) project(n *mnode, single bool) (any, error) {
	if tree == nil {
		if n.kind == kindLeaf {
			return json.RawMessage(n.raw), nil
		}
		return json.RawMessage(n.appendJSON(make([]byte, 0, n.size))), nil
	}
	var fields map[string]json.RawMessage
	var items []json.RawMessage
	if n.kind == kindLeaf {
		raw := bytes.TrimSpace(n.raw)
		if len(raw) == 0 {
			return nil, nil
		}
		switch raw[0] {
		case '{':
			if err := json.Unmarshal(raw, &fields); err != nil {
				return nil, err
			}
		case '[':
			if err := json.Unmarshal(raw, &items); err != nil {
				return nil, err
			}
		default:
			return nil, nil
		}
	}
	var object map[string]any
	var array []any
	for part, subtree := range tree {
		var child *mnode
		switch k := part.(type) {
		case string:
			if raw, ok := fields[k]; ok {
				child = &mnode{raw: raw}
			} else {
				child = n.kidByKey(k)
			}
		case int:
			if k < len(items) {
				child = &mnode{raw: items[k]}
			} else if n.kind == kindArray && k < len(n.kids) {
				child = n.kids[k]
			}
		}
		if child == nil {
			continue
		}
		value, err := subtree.project(child, single)
		if err != nil || single {
			return value, err
		}
		if value == nil {
			continue
		}
		switch k := part.(type) {
		case string:
			if object == nil {
				object = make(map[string]any)
			}
			object[k] = value
		case int:
			if k >= len(array) {
				array = append(array, make([]any, k+1-len(array))...)
			}
			array[k] = value
		}
	}
	if object != nil {
		return object, nil
	}
	if array != nil {
		return array, nil
	}
	return nil, nil
}

func (tree pathTree) body(root *mnode, single bool) (json.RawMessage, error) {
	if root == nil {
		return json.RawMessage("null"), nil
	}
	value, err := tree.project(root, single)
	if err != nil {
		return nil, err
	}
	if single {
		if value == nil {
			return json.RawMessage("null"), nil
		}
		return value.(json.RawMessage), nil
	}
	if value == nil {
		if root.kind == kindArray || firstJSONByte(root.raw) == '[' {
			return json.RawMessage("[]"), nil
		}
		if firstJSONByte(root.raw) == 'n' {
			return json.RawMessage("null"), nil
		}
		return json.RawMessage("{}"), nil
	}
	return json.Marshal(value)
}

// Limit both the number and size of entries: selections come from clients,
// and a quiet state can keep the same version indefinitely.
const (
	maxProjectionEntries = 64
	maxProjectionBytes   = 8 << 20
)

type projection struct {
	once sync.Once
	body json.RawMessage
	root string
	err  error
}

type projectionCache struct {
	entries map[string]*projection
	bytes   int
}

// Caller holds data.mut for reading. Concurrent subscribers share the first
// computation for their selection without serialising unrelated projections.
func (s *State) projectionFor(key string, tree pathTree, single bool) *projection {
	d := &s.data
	cache := &d.projections
	d.patchMut.Lock()
	p := cache.entries[key]
	if p == nil {
		p = new(projection)
		if len(cache.entries) < maxProjectionEntries {
			if cache.entries == nil {
				cache.entries = make(map[string]*projection)
			}
			cache.entries[key] = p
		}
	}
	d.patchMut.Unlock()
	p.once.Do(func() {
		p.body, p.err = tree.body(d.root, single)
		if p.err == nil {
			p.root = selectiveRoot(key, p.body)
		}
		d.patchMut.Lock()
		defer d.patchMut.Unlock()
		if cache.entries[key] != p {
			return
		}
		size := len(key) + len(p.body)
		if p.err != nil || cache.bytes+size > maxProjectionBytes {
			delete(cache.entries, key)
			return
		}
		cache.bytes += size
	})
	return p
}
