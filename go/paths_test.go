package velox_test

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jpillora/velox"
)

func TestPathsOf(t *testing.T) {
	var w struct {
		OpenAI struct {
			Codex struct {
				Profile string
				Models  map[string]string
			}
		}
	}
	want := []string{"OpenAI.Codex.Profile", "OpenAI.Codex.Models"}
	for _, v := range []any{w, &w} {
		if got := velox.PathsOf(v); !slices.Equal(got, want) {
			t.Fatalf("PathsOf(%T) = %q, want %q", v, got, want)
		}
	}
}

func TestPathsOfJSONFields(t *testing.T) {
	type details struct {
		ID      *int   `json:"id,omitempty"`
		Display string `json:"display.name"`
	}
	type record struct {
		sync.Mutex
		details
		More    *details `json:"more info,omitempty"`
		Items   []details
		Flags   [2]bool `json:",omitempty"`
		Other   any
		Updated time.Time
		Skipped details `json:"-"`
		private string
		Next    *record
	}
	want := []string{
		"id", `["display.name"]`, `["more info"].id`, `["more info"]["display.name"]`,
		"Items", "Flags", "Other", "Updated",
	}
	if got := velox.PathsOf((*record)(nil)); !slices.Equal(got, want) {
		t.Fatalf("PathsOf = %q, want %q", got, want)
	}
}

func TestPathsOfNoLeaves(t *testing.T) {
	type ignored struct {
		Ignored int `json:"-"`
	}
	for _, v := range []any{nil, 42, map[string]int{}, struct{}{}, ignored{}} {
		if got := velox.PathsOf(v); len(got) != 0 {
			t.Errorf("PathsOf(%T) = %q, want no paths", v, got)
		}
	}
}

func TestPathsFromTypeRejectsInvalidSelection(t *testing.T) {
	c, err := velox.NewClient(":", &struct{ Field string }{})
	if err != nil {
		t.Fatal(err)
	}
	c.PathsFromType = true
	c.Retry = false
	c.Path = "Field"
	if err := c.Connect(t.Context()); err == nil || !strings.Contains(err.Error(), "PathsFromType") {
		t.Errorf("Connect with Path returned %v", err)
	}
	c.Path = ""
	c.Paths = []string{"Field"}
	if err := c.Connect(t.Context()); err == nil || !strings.Contains(err.Error(), "PathsFromType") {
		t.Errorf("Connect with Paths returned %v", err)
	}

	empty, err := velox.NewClient(":", &struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	empty.PathsFromType = true
	empty.Retry = false
	if err := empty.Connect(t.Context()); err == nil || !strings.Contains(err.Error(), "PathsFromType") {
		t.Errorf("Connect with no leaves returned %v", err)
	}
}
