package velox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const (
	maxSyncPaths    = 128
	maxSelectiveURL = 7 << 10
)

var errSelectiveURL = fmt.Errorf("velox: selective sync request path and query exceed %d bytes", maxSelectiveURL)

// syncNameLen returns the length of the leading bare name in s.
// A key needs bracket notation when the name doesn't span the entire key.
func syncNameLen(s string) int {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || i > 0 && '0' <= c && c <= '9' {
			continue
		}
		return i
	}
	return len(s)
}

// parseSyncPath accepts a small JSONPath subset: key.child, ["quoted key"],
// and [0]. A leading $. is optional; an empty path names the whole document.
func parseSyncPath(path string) ([]any, error) {
	if path == "" {
		return nil, nil
	}
	if len(path) > 1024 {
		return nil, fmt.Errorf("velox: invalid selective sync path %q", path)
	}
	if path[0] != '$' {
		if path[0] == '.' || path[0] == '[' {
			path = "$" + path
		} else {
			path = "$." + path
		}
	}
	if len(path) < 3 {
		return nil, fmt.Errorf("velox: invalid selective sync path %q", path)
	}
	var parts []any
	for i := 1; i < len(path); {
		switch path[i] {
		case '.':
			start := i + 1
			i = start + syncNameLen(path[start:])
			if i == start {
				return nil, fmt.Errorf("velox: invalid selective sync path %q", path)
			}
			parts = append(parts, path[start:i])
		case '[':
			i++
			if i < len(path) && path[i] == '"' {
				start := i
				i++
				for i < len(path) {
					if path[i] == '\\' {
						i += 2
						continue
					}
					if path[i] == '"' {
						break
					}
					i++
				}
				if i >= len(path)-1 || path[i+1] != ']' {
					return nil, fmt.Errorf("velox: invalid selective sync path %q", path)
				}
				var key string
				if err := json.Unmarshal([]byte(path[start:i+1]), &key); err != nil {
					return nil, fmt.Errorf("velox: invalid selective sync path: %w", err)
				}
				parts = append(parts, key)
				i += 2
			} else {
				start := i
				for i < len(path) && path[i] >= '0' && path[i] <= '9' {
					i++
				}
				if start == i || i >= len(path) || path[i] != ']' || (i-start > 1 && path[start] == '0') {
					return nil, fmt.Errorf("velox: invalid selective sync path %q", path)
				}
				index, err := strconv.Atoi(path[start:i])
				if err != nil {
					return nil, fmt.Errorf("velox: invalid selective sync path: %w", err)
				}
				parts = append(parts, index)
				i++
			}
		default:
			return nil, fmt.Errorf("velox: invalid selective sync path %q", path)
		}
	}
	if len(parts) == 0 || strings.ContainsRune(path, 0) {
		return nil, fmt.Errorf("velox: invalid selective sync path %q", path)
	}
	return parts, nil
}

// parseSyncPaths puts path sets in a stable order for wire acknowledgements
// and resume hashes. Empty sets select the whole document.
func parseSyncPaths(paths []string) ([]string, [][]any, error) {
	if len(paths) > maxSyncPaths {
		return nil, nil, fmt.Errorf("velox: too many selective sync paths (maximum %d)", maxSyncPaths)
	}
	ordered := slices.Clone(paths)
	slices.Sort(ordered)
	parts := make([][]any, 0, len(ordered))
	unique := make([]string, 0, len(ordered))
	for _, path := range ordered {
		if path == "" {
			return nil, nil, fmt.Errorf("velox: an empty path cannot be combined with other paths")
		}
		if len(unique) > 0 && unique[len(unique)-1] == path {
			continue
		}
		parsed, err := parseSyncPath(path)
		if err != nil {
			return nil, nil, err
		}
		for _, part := range parsed {
			if index, ok := part.(int); ok && index > 65535 {
				return nil, nil, fmt.Errorf("velox: array index %d exceeds multi-path limit 65535", index)
			}
		}
		unique, parts = append(unique, path), append(parts, parsed)
	}
	return unique, parts, nil
}

func selectiveRoot(path string, body []byte) string {
	h := sha256.New()
	h.Write([]byte(path))
	h.Write([]byte{0})
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// encodeSyncPaths keeps the original array for legacy servers when it fits.
// A grouped request maps literal prefixes to suffixes. Concatenation preserves
// the exact path spelling used for acknowledgements and resume tokens.
func encodeSyncPaths(paths []string, budget int) string {
	flat, _ := json.Marshal(paths)
	size := len(url.QueryEscape(string(flat)))
	if len(paths) <= 32 && size <= budget {
		return string(flat)
	}
	groups := make(map[string][]string)
	for _, path := range paths {
		i := strings.LastIndexByte(path, '.') + 1
		groups[path[:i]] = append(groups[path[:i]], path[i:])
	}
	grouped, _ := json.Marshal(groups)
	if len(url.QueryEscape(string(grouped))) < size {
		return string(grouped)
	}
	return string(flat)
}

func decodeSyncPaths(value string) ([]string, error) {
	var paths []string
	if strings.HasPrefix(strings.TrimSpace(value), "{") {
		var groups map[string][]string
		if err := json.Unmarshal([]byte(value), &groups); err != nil {
			return nil, err
		}
		for prefix, suffixes := range groups {
			if len(suffixes) == 0 || len(paths)+len(suffixes) > maxSyncPaths {
				return nil, fmt.Errorf("invalid path group size")
			}
			for _, suffix := range suffixes {
				if suffix == "" {
					return nil, fmt.Errorf("empty path suffix")
				}
				paths = append(paths, prefix+suffix)
			}
		}
	} else if err := json.Unmarshal([]byte(value), &paths); err != nil {
		return nil, err
	}
	if paths == nil {
		return nil, fmt.Errorf("expected a path array or non-empty prefix groups")
	}
	return paths, nil
}
