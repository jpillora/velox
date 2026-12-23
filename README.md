# velox

[![GoDoc](https://godoc.org/github.com/jpillora/velox?status.svg)](https://godoc.org/github.com/jpillora/velox)

Real-time JS object synchronisation over SSE and WebSockets in Go and JavaScript (Node.js and browser)

### Features

- Simple API
- Synchronise any JSON marshallable struct in Go
- Synchronise any JSON stringifiable struct in Node
- Delta updates via merkle-tree diffing: patches address individual object keys
  and array elements, and an insertion or deletion anywhere in an array travels
  as a single splice
- Reconnects and page reloads resume from a small patch instead of the full
  document, however many versions were missed (see [Protocol](#protocol))
- Opt-in browser persistence, so a reload resumes from local storage
- Falls back to [JSON Merge Patch (RFC 7386)](https://tools.ietf.org/html/rfc7386)
  for older clients and servers, negotiated automatically
- Supports [Server-Sent Events (EventSource)](https://en.wikipedia.org/wiki/Server-sent_events) and [WebSockets](https://en.wikipedia.org/wiki/WebSocket)
- SSE [client-side poly-fill](https://github.com/remy/polyfills/blob/master/EventSource.js) to fallback to long-polling in older browsers (IE8+).
- Generic `VMap` and `VSlice` containers with automatic locking and push-on-write
- Go client (`velox.Client[T]`) for server-to-server sync
- Selective sync of JSON subtrees or the fields declared by a Go client

### Quick Usage

Server (Go)

```go
type Foo struct {
	velox.State
	A, B int
}
foo := &Foo{}
http.Handle("/velox.js", velox.JS)
http.Handle("/sync", velox.SyncHandler(foo))
// make changes and push to all clients
foo.A = 42
foo.B = 21
foo.Push()
```

### Node / Browser

Server (Node)

```js
//syncable object
let foo = {
  a: 1,
  b: 2
};
//express server
let app = express();
//serve velox.js client library (assets/dist/velox.min.js)
app.get("/velox.js", velox.JS);
//serve velox sync endpoint for foo (adds $push method)
app.get("/sync", velox.handle(foo));
//make changes
foo.a = 42;
foo.b = 21;
//push to client
foo.$push();
```

Client (Node and Browser)

```js
// load script /velox.js
var foo = {};
var v = velox("/sync", foo);
v.onupdate = function() {
  //foo.A === 42 and foo.B === 21
};
```

### Selective sync

Set a path when connecting to receive just one subtree. The local value is
the subtree itself, without its ancestors. Both Go and Node servers support
`name`, `items[0]`, and `["key with spaces"]` (including combinations).
The `$.` prefix is optional for compatibility; an empty path selects the
whole document. Wildcards and filters are not supported. A path that does not
exist clears the local value. Configure the path before connecting and keep it
fixed for the life of the client.

```go
type Machine struct {
	Name string `json:"name"`
}
var local Machine
client, err := velox.NewClient("https://example.com/sync", &local)
if err != nil { panic(err) }
client.Path = `machines.local`
// client.Connect(ctx) now fills local with machines.local only.
```

```js
const local = {};
const client = velox.sse("/sync", local, {path: "machines.local"});
```

The selected value may be an object or array (use a Go struct, map, or slice
pointer and a matching JavaScript object or array). The server sends only that
value on first connect and when it changes; changes elsewhere advance the
version with an empty update. Selective clients do not retain the full document.
An older server that ignores `path` is rejected by the client. Selected subtree
changes currently use snapshots rather than fine-grained operations, so a
frequently changing large subtree may use more bandwidth than full v3 sync.

For several subtrees, use `Paths` in Go or `paths` in JavaScript. The local
value keeps their original locations:

```go
client.Paths = []string{"machines.local", "settings.theme"}
```

```js
const local = {};
velox.sse("/sync", local, {paths: ["machines.local", "settings.theme"]});
// local: {machines: {local: ...}, settings: {theme: ...}}
```

Use either `Path` or `Paths`. An empty path list selects the whole document.
`Paths` preserves hierarchy even when it contains just one path; `Path` returns
that one subtree directly.
Missing paths are omitted from the projection; if paths overlap, the parent
selection includes its entire subtree. Array positions remain at their original
indices, with `null` placeholders before selected entries.

A request can select **128 paths** of up to **1,024 UTF-8 bytes each**.
Array indices in multi-path selections are limited to 65,535. The encoded
request path and query together must fit in **7 KiB** (7,168 bytes), including
existing query parameters and any resume tokens. Leave room for those tokens
when choosing a selection. A proxy can impose a smaller limit.

In Go, set `PathsFromType` to derive the selection from the local struct
when `Connect` starts.

```go
var w struct {
    OpenAI struct {
        Codex struct {
            Profile string
            Models  map[string]string
        }
    }
}
client, err := velox.NewClient(url, &w)
if err != nil { panic(err) }
client.PathsFromType = true
// Connect requests OpenAI.Codex.Profile and OpenAI.Codex.Models.
```

You can also set `client.Paths = velox.PathsOf(&w)` directly. The helper
uses JSON field names, skips `json:"-"`, and follows nested structs and
struct pointers even when nil. Maps, slices, arrays and fields with custom
JSON or text decoders are selected whole. Recursive references are skipped.

Use `PathsFromType` on its own. It rejects types with no selectable fields
so an empty selection can't accidentally request the whole document.
The same path count and URL limits apply.

### API

Server API (Go)

[![GoDoc](https://godoc.org/github.com/jpillora/velox?status.svg)](https://godoc.org/github.com/jpillora/velox)

Server API (Node)

- `velox.handle(object)` _function_ returns `v` - Creates a new route handler for use with express
- `velox.state(object)` _function_ returns `state` - Creates or restores a velox state from a given object
- `state.handle(req, res)` _function_ returns `Promise` - Handle the provided `express` request/response. Resolves on connection close. Rejects on any error.

Client API (Node and Browser)

- `velox(url, object)` _function_ returns `v` - Creates a new SSE velox connection
- `velox.sse(url, object)` _function_ returns `v` - Creates a new SSE velox connection
- `velox.ws(url, object)` _function_ returns `v` - Creates a new WS velox connection
- `v.onupdate(object)` _function_ - Called when a server push is received
- `v.onerror(err)` _function_ - Called when a connection error occurs
- `v.onconnect()` _function_ - Called when the connection is opened
- `v.ondisconnect()` _function_ - When the handler declares no parameters (arity 0, the default), it is called once on each disconnect as a transition notification while velox continues to reconnect on its own with exponential backoff.
- `v.ondisconnect(retry)` _function_ - When the handler declares a `retry` parameter (arity 1), velox suppresses its own backoff retries and instead invokes this handler on every connection close (including while offline), passing a `retry` trigger so the caller controls reconnect timing (e.g. to drive a visible countdown). Call `retry()` to reconnect.
- `v.onchange(bool)` _function_ - Called when the connection is opened or closed
- `v.connected` _bool_ - Denotes whether the connection is currently open
- `v.ws` _bool_ - Denotes whether the connection is in web sockets mode
- `v.sse` _bool_ - Denotes whether the connection is in server-sent events mode

### Example

See this [simple `example/`](example/) and view it live here: https://velox.jpillora.com

![screenshot](https://cloud.githubusercontent.com/assets/633843/13481947/8eea1804-e13d-11e5-80c8-be9317c54fbc.png)

_Here is a screenshot from this example page, showing the messages arriving as either a full replacement of the object or just a delta. The server will send which ever is smaller._

### VMap and VSlice

`VMap[K, V]` and `VSlice[V]` are generic containers that automatically lock the
root struct and push changes to clients on every write operation. This removes
the need to manually call `Lock`/`Unlock`/`Push` when mutating map or slice
fields.

```go
type App struct {
	sync.RWMutex
	velox.State
	Settings velox.VMap[string, string] `json:"settings"`
	Scores   velox.VMap[string, int]    `json:"scores"`
	Logs     velox.VSlice[string]       `json:"logs"`
}

app := &App{}
http.Handle("/sync", velox.SyncHandler(app))

// Each call locks the RWMutex, mutates the data, and pushes (throttled).
// No manual Lock/Unlock/Push needed.
app.Settings.Set("theme", "dark")
app.Scores.Batch(func(data map[string]int) {
	data["alice"] = 100
	data["bob"] = 85
})
app.Logs.Append("server started")
```

`SyncHandler` automatically binds all `VMap`/`VSlice` fields to the struct's
mutex and `State` pusher. On the client side, `velox.Client[T]` rebinds after
each update.

**How locking works:**

- Write methods (`Set`, `Delete`, `Append`, `Update`, `Batch`, `Clear`) acquire
  the root struct's `Lock()`, mutate the data, call `State.Push()`, then
  `Unlock()`.
- Read methods (`Get`, `Len`, `Keys`, `Values`, `Snapshot`, `Range`) use
  `RLock()`/`RUnlock()` when the root struct embeds `sync.RWMutex`, allowing
  concurrent readers. Falls back to `Lock()`/`Unlock()` for `sync.Mutex`.
- `State.Push()` is throttled (default 200ms) and non-blocking -- it spawns a
  goroutine that waits for the lock to be released, marshals the struct, computes
  a delta, and sends it to all connected clients. Rapid mutations are coalesced
  into fewer pushes.
- `MarshalJSON`/`UnmarshalJSON` on VMap/VSlice do not lock -- the parent already
  holds the lock during marshal.

**VMap methods:**

| Write (lock + push) | Read (rlock) |
|---|---|
| `Set(key, value)` | `Get(key) (V, bool)` |
| `Delete(key)` | `Has(key) bool` |
| `Update(key, func(*V)) bool` | `Len() int` |
| `Batch(func(map[K]V))` | `Keys() []K` |
| `Clear()` | `Values() []V` |
| | `Snapshot() map[K]V` |
| | `Range(func(K, V) bool)` |

**VSlice methods:**

| Write (lock + push) | Read (rlock) |
|---|---|
| `Set([]V)` | `Get() []V` |
| `Append(values...)` | `At(index) (V, bool)` |
| `SetAt(index, value) bool` | `Len() int` |
| `DeleteAt(index) bool` | `Range(func(int, V) bool)` |
| `Update(index, func(*V)) bool` | |
| `Batch(func(*[]V))` | |
| `Clear()` | |

The original container design and migration plan is available in the [VMap and VSlice design notes](https://github.com/jpillora/velox/blob/master/docs/VMAPSLICE.md).

### Protocol

velox speaks two protocols and negotiates between them, so old and new
client/server pairings keep working in both directions. A client advertises what
it wants with the `p` query parameter; anything below 3, including its absence,
is served v2 exactly as before. Clients keep both appliers and choose per
message, so asking for v3 and being answered in v2 -- an older server, or a
deployment mid-rollout -- is handled rather than an error.

**v2** sends either a full snapshot or an RFC 7386 merge patch, and a patch only
exists for one version hop. A client that lagged, reconnected or reloaded the
page gets the whole document.

**v3** maintains a merkle tree over the state. Unchanged subtrees are shared
between versions rather than re-diffed, so recent versions are cheap to retain
and a patch can be computed between any two of them. Updates carry:

| field | meaning |
|---|---|
| `root` | opaque token naming the tree the client holds after applying |
| `base` | the tree `ops` applies to |
| `ops` | ordered operation list |

Operations address one child each:

| operation | meaning |
|---|---|
| `["s", path, value]` | assign; `path` targets the child |
| `["d", path]` | delete; `path` targets the child |
| `["n", path, length]` | truncate; `path` targets the array |
| `["x", path, start, delete, values?]` | splice; `path` targets the array |

Path elements are strings for object keys and numbers for array indices, so a
numeric-looking key never collides with an index. Unlike v2, changing one element
of an array does not resend the array. Arrays are only ever changed by `s`, `n`
and `x`; a `d` against an array index is invalid and both appliers reject it.

Array diffs compare the two versions' element hashes serially from both ends.
Elements that survive the trim never travel; an in-place edit diffs pairwise,
and a length change becomes one `x` — inserting or deleting anywhere in a long
array costs a single operation carrying only the affected values, where a purely
positional differ would reassign every element after the change. A pure tail
truncation stays the smaller `n`.

When the operations describing a change would still cost more than the subtree
they patch — reversing a long array, say, which defeats the trim entirely — the
differ sends the subtree instead, so v3 is never much worse than v2 even on the
shapes positional operations handle badly.

A client applies operations only when their `base` matches the root it holds.
Because hashes are opaque it cannot check anything else, and operations applied
to the wrong base often succeed. On a mismatch, or any failed operation, it
discards its document and reconnects for a full snapshot rather than carrying on
with state it knows is wrong.

Root hashes are **server-internal and opaque**: clients store them and echo them
back as `h`, and never recompute them. That keeps cross-language JSON
canonicalisation out of the protocol, and means the Go and Node servers need not
agree on a hash function.

**Selective sync** uses v3. Both servers compile the requested paths into a
prefix tree once per connection, then walk the selected branches of the
published Merkle tree. Subscribers with identical selections share the result
for the current state version. Each state caches up to 64 projections with a
combined 8 MiB budget for keys and bodies. Larger results still sync.

Clients send the `paths` query parameter as a JSON array for up to 32 paths
when it fits. For larger selections or longer URLs they use the shorter of
the array and a JSON object grouping suffixes under shared prefixes. For
example, `{"OpenAI.Codex.":["Models","Profile"]}` expands to
`["OpenAI.Codex.Models","OpenAI.Codex.Profile"]`. Upgrade servers before
using grouped requests or more than 32 paths.

Clients request short acknowledgements with `pa=1`. The first non-ping
update on each connection echoes the full sorted, deduplicated list. Later
updates can send `"pa":true` in its place, including empty updates for
unrelated changes. Clients still accept a matching full list on every update,
and servers keep sending it to clients that omit `pa=1`.

**Resuming.** A client reconnects with `?p=3&id=…&v=…&h=…`. If the server still
retains that tree it replies with operations spanning however many versions were
missed; otherwise it sends a full snapshot. The window is bounded by
`HistoryWindow` (default 5m) and `HistoryMaxNodes`.

Browser clients can opt into persisting the document, which turns a page reload
into the same cheap resume:

```js
velox("/velox", obj, {persist: true}); // or {persist: "my-key", storage: …}
```

Writes are debounced and a quota failure disables persistence rather than
breaking the connection. A stale stored version is harmless -- it only widens the
resume patch.

**Tuning.** `MerkleLeafSize` (default 512) is the subtree size below which the
tree stores an opaque leaf rather than addressable children: larger values mean a
smaller tree and coarser patches. `Incremental` additionally lets VMap/VSlice
reuse their previous encoding when unchanged, so a push re-encodes only what
moved; it engages only for element types that cannot be mutated through a handed
-out copy, and `VerifyIncremental` re-marshals on every push to catch a stale
cache.

### Notes

- Object synchronization is one way (server to client) only.
- JS object properties beginning with `$` will be ignored to play nice with Angular.
- JS object with an `$apply` function will automatically be called on each update to play nice with Angular.

### Changelog

**[v0.10.0](https://github.com/jpillora/velox/releases/tag/v0.10.0)** — protocol v3: merkle-tree state sync

- A merkle tree over the state's encoded form shares unchanged subtrees between
  versions, so recent history is cheap to retain and a patch can span any two
  retained versions
- Reconnects and page reloads resume with one small patch, however many
  versions were missed (`HistoryWindow`, default 5m)
- Per-element array operations, with an insertion or deletion anywhere in an
  array travelling as a single splice
- Opt-in browser persistence: a reload resumes from local storage
- Client-added properties survive updates; a diverged client resyncs with a
  fresh snapshot instead of carrying wrong state
- Both servers rebuilt around windowed diffing — a push scans only the byte
  range that changed. On the ~340KB benchmark fixture: Go small-delta diff
  5.25ms → 0.23ms, Node push pipeline 5.6ms → 1.3ms, Node history memory
  366KB → 9KB per retained version
- v2 (RFC 7386 merge patch) negotiated automatically for older clients and
  servers, in both directions

Earlier versions are on the [releases page](https://github.com/jpillora/velox/releases).

#### MIT License

Copyright © 2018 Jaime Pillora &lt;dev@jpillora.com&gt;

Permission is hereby granted, free of charge, to any person obtaining
a copy of this software and associated documentation files (the
'Software'), to deal in the Software without restriction, including
without limitation the rights to use, copy, modify, merge, publish,
distribute, sublicense, and/or sell copies of the Software, and to
permit persons to whom the Software is furnished to do so, subject to
the following conditions:

The above copyright notice and this permission notice shall be
included in all copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED 'AS IS', WITHOUT WARRANTY OF ANY KIND,
EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF
MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT.
IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY
CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT,
TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE
SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.
