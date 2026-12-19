package velox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProjectionAcrossMerkleLeaves(t *testing.T) {
	const doc = `{"a":{"b":[{"v":1},{"v":null,"hidden":2}],"n":9007199254740993,"x":{"y":3}},"ignore":true}`
	_, parts, err := parseSyncPaths([]string{"a.b[1].v", "a.b[2].v", "a.b[0].absent", "a.n", "a.x.y", "$.a.x", "ignore.foo", "a.b.unknown"})
	if err != nil {
		t.Fatal(err)
	}
	tree := compilePaths(parts)
	for _, size := range []int{1, 25, 512} {
		root := buildTree(t, size, nil, "", doc)
		got, err := tree.body(root, false)
		if err != nil || string(got) != `{"a":{"b":[null,{"v":null}],"n":9007199254740993,"x":{"y":3}}}` {
			t.Fatalf("leaf size %d: %s, %v", size, got, err)
		}
	}
}

func TestProjectionCacheSharedAndBounded(t *testing.T) {
	doc := `{"a":1,"b":2}`
	s := New(func() (json.RawMessage, error) { return json.RawMessage(doc), nil })
	tree := compilePaths([][]any{{"a"}})
	get := func(key string, tree pathTree) *projection {
		s.data.mut.RLock()
		defer s.data.mut.RUnlock()
		return s.projectionFor(key, tree, true)
	}
	var wg sync.WaitGroup
	var results [24]*projection
	for i := range results {
		wg.Go(func() { results[i] = get("a", tree) })
	}
	wg.Wait()
	for _, p := range results {
		if p != results[0] || string(p.body) != "1" {
			t.Fatal("concurrent readers did not share a projection")
		}
	}
	for i := range maxProjectionEntries + 1 {
		name := fmt.Sprintf("missing%d", i)
		get(name, compilePaths([][]any{{name}}))
	}
	if len(s.data.projections.entries) != maxProjectionEntries {
		t.Fatal("cache entry limit not enforced")
	}
	for _, value := range []string{"null", `{"a":3}`} {
		doc = value
		if _, err := s.refresh(); err != nil {
			t.Fatal(err)
		}
		if len(s.data.projections.entries) != 0 || s.data.projections.bytes != 0 {
			t.Fatal("retained stale projections")
		}
		p := get("a", tree)
		if p == results[0] || string(p.body) == "1" {
			t.Fatal("stale projection after publish")
		}
	}
	s.data.projections.bytes = maxProjectionBytes
	if p := get("b", compilePaths([][]any{{"b"}})); string(p.body) != "null" || s.data.projections.entries["b"] != nil {
		t.Fatal("over-budget cache retained a new projection")
	}
}

func TestSelectiveRequestLimits(t *testing.T) {
	for _, text := range []string{`{}`, `{"a.":[]}`, `{"a.":null}`, `{"a.":[null]}`, `{"a.":[""]}`, `{"a.":[1]}`} {
		if _, err := decodeSyncPaths(text); err == nil {
			t.Errorf("accepted %s", text)
		}
	}
	paths := make([]string, maxSyncPaths)
	for i := range paths {
		paths[i] = fmt.Sprintf("OpenAI.Codex.%s.Field%03d", strings.Repeat("a", 100), i)
	}
	if _, _, err := parseSyncPaths(append(paths, "extra")); err == nil {
		t.Fatal("accepted too many paths")
	}
	if _, _, err := parseSyncPaths([]string{strings.Repeat("a", 1025)}); err == nil {
		t.Fatal("accepted long path")
	}
	if enc := encodeSyncPaths(paths[:2], maxSelectiveURL); enc[0] != '[' {
		t.Fatal("lost legacy array format")
	}
	if enc := encodeSyncPaths(paths[:2], 160); enc[0] != '{' {
		t.Fatal("did not compact to fit")
	}
	grouped := encodeSyncPaths(paths, maxSelectiveURL)
	if grouped[0] != '{' || len(url.QueryEscape(grouped)) > maxSelectiveURL {
		t.Fatal("expected compact encoding")
	}
	got, err := decodeSyncPaths(grouped)
	if err != nil || !slices.Equal(paths, got) {
		t.Fatalf("grouped selection failed: %v", err)
	}
	if _, err := decodeSyncPaths(strings.Replace(grouped, `"]}`, `","extra"]}`, 1)); err == nil {
		t.Fatal("accepted too many grouped paths")
	}

	largeURL := "http://example.com/sync?token=" + strings.Repeat("x", maxSelectiveURL)
	c, _ := NewClient(largeURL, &struct{ X int }{})
	c.PathsFromType = true
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := c.Connect(ctx); !errors.Is(err, errSelectiveURL) {
		t.Fatalf("oversized request: %v", err)
	}
	s := NewAny(map[string]int{"X": 1})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, largeURL+"&p=3&paths=%5B%22X%22%5D", nil))
	if w.Code != http.StatusRequestURITooLong {
		t.Fatalf("oversized URL: %d", w.Code)
	}
}

func TestSelectiveCompactRequestAndAck(t *testing.T) {
	const prefix = "OpenAI.Codex."
	paths := make([]string, maxSyncPaths)
	fields := map[string]int{"secret": 9}
	for i := range paths {
		key := fmt.Sprintf("field%03d", i)
		fields[key] = i
		paths[i] = prefix + key
	}
	s := NewAny(map[string]any{"OpenAI": map[string]any{"Codex": fields}})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if !strings.HasPrefix(q.Get("paths"), "{") || q.Get("pa") != "1" {
			t.Error("missing compact selection or ack negotiation")
		}
		s.ServeHTTP(w, r)
	}))
	defer server.Close()
	var local struct {
		OpenAI struct{ Codex map[string]int }
	}
	c, _ := NewClient(server.URL, &local)
	c.Paths = paths
	c.Retry = false
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c.OnUpdate = cancel
	if err := c.Connect(ctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(local.OpenAI.Codex) != maxSyncPaths || local.OpenAI.Codex["field127"] != 127 || local.OpenAI.Codex["secret"] != 0 {
		t.Fatal("wrong projection")
	}
	// The first frame of a resumed connection has to identify its selection.
	c.URL = "http://example.com"
	c.HTTPClient = &http.Client{Transport: ackTransport{}}
	if err := c.Connect(t.Context()); !errors.Is(err, ErrSelectiveUnsupported) {
		t.Fatalf("short ack before full echo: %v", err)
	}
}

type ackTransport struct{}

func (ackTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	fmt.Fprint(w, ":ok\n\ndata: {\"pa\":true,\"root\":\"new\",\"version\":2,\"body\":{}}\n\n")
	return w.Result(), nil
}

func TestSelectiveAckNegotiation(t *testing.T) {
	doc := `{"a":1}`
	s := New(func() (json.RawMessage, error) { return json.RawMessage(doc), nil })
	paths, parts, _ := parseSyncPaths([]string{"a"})
	var clients []*conn
	for _, short := range []bool{false, true} {
		c := newConn(1, "test", s, 0, ProtoVersion, "")
		c.setPaths(paths, parts, short)
		c.transport = &selectedCapture{}
		c.Push()
		clients = append(clients, c)
	}
	for _, value := range []string{`{"a":1,"b":2}`, `{"a":2}`} {
		doc = value
		if _, err := s.refresh(); err != nil {
			t.Fatal(err)
		}
		for _, c := range clients {
			c.Push()
		}
	}
	for _, c := range clients {
		frames := c.transport.(*selectedCapture).updates
		if len(frames) != 3 || string(frames[1].Ops) != "[]" || string(frames[2].Body) != `{"a":2}` {
			t.Fatal("missing no-op or snapshot")
		}
		for i, frame := range frames {
			short := i > 0 && c.shortAck
			if frame.PathsAck != short || (short && frame.Paths != nil) || (!short && !slices.Equal(frame.Paths, paths)) {
				t.Fatalf("wrong acknowledgement: %+v", frame)
			}
		}
	}
}

func BenchmarkSelectiveProjection(b *testing.B) {
	fields := map[string]string{}
	var paths []string
	for i := range maxSyncPaths {
		name := fmt.Sprintf("Field%03d", i)
		fields[name] = "model-string"
		paths = append(paths, "OpenAI.Codex."+name)
	}
	s := NewAny(map[string]any{"ignored": strings.Repeat("x", 65536), "OpenAI": map[string]any{"Codex": fields}})
	for _, n := range []int{2, 8, 32, 128} {
		ordered, parts, err := parseSyncPaths(paths[:n])
		if err != nil {
			b.Fatal(err)
		}
		c := newConn(1, "test", s, 0, ProtoVersion, "")
		c.setPaths(ordered, parts, true)
		b.Run(fmt.Sprintf("paths=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := c.selection.body(s.data.root, false); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("cached=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s.data.mut.RLock()
				p := s.projectionFor(c.selectionKey, c.selection, false)
				s.data.mut.RUnlock()
				if p.err != nil {
					b.Fatal(p.err)
				}
			}
		})
	}
}
