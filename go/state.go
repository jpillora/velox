package velox

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Pusher implements a push method,
// similar to Flush
type Pusher interface {
	Push() bool
}

var (
	//MinThrottle is the minimum manual State.Throttle value.
	//15ms is approximately highest resolution on the JS eventloop.
	MinThrottle = 15 * time.Millisecond
	//DefaultThrottle is the default State.Throttle value.
	DefaultThrottle = 200 * time.Millisecond
	//DefaultWriteTimeout is the default State.Throttle value.
	DefaultWriteTimeout = 30 * time.Second
	//DefaultPingInterval is the default State.PingInterval value.
	DefaultPingInterval = 25 * time.Second
)

// State must be embedded into a struct to make it syncable.
type State struct {
	//configuration
	Locker       sync.Locker   `json:"-"` // Locker optionally overrides the lock used during marshal/unmarshal.
	Data         MarshalFunc   `json:"-"` // Data is called each Push to get the current state of the object.
	Throttle     time.Duration `json:"-"` // Throttle is the minimum time between pushes.
	WriteTimeout time.Duration `json:"-"` // WriteTimeout is the maximum time to wait for a write to complete.
	PingInterval time.Duration `json:"-"` // PingInterval is the time between pings to the client.
	Debug        bool          `json:"-"` // Debug is used to enable debug logging.
	//MerkleLeafSize is the subtree size below which the merkle tree stores an
	//opaque leaf instead of addressable children. Larger values mean a smaller
	//tree and coarser patches. Defaults to DefaultMerkleLeafSize.
	MerkleLeafSize int `json:"-"`
	//HistoryWindow is how far back a protocol v3 client may resume from.
	//Defaults to DefaultHistoryWindow.
	HistoryWindow time.Duration `json:"-"`
	//HistoryMaxNodes caps the merkle nodes the resume history retains.
	//Defaults to DefaultHistoryMaxNodes.
	HistoryMaxNodes int `json:"-"`
	//MaxWebSocketMessageSize is the largest inbound WebSocket data message the
	//server accepts. Velox clients only send a small keepalive, so the default
	//is deliberately small; raise it only when an application has an explicit
	//inbound WebSocket protocol of its own.
	MaxWebSocketMessageSize int64 `json:"-"`
	//CheckOrigin optionally controls which browser origins may open a WebSocket
	//sync connection. Nil uses gorilla/websocket's safe same-origin default.
	//Set it only when cross-origin WebSocket access is intentionally allowed.
	CheckOrigin func(*http.Request) bool `json:"-"`
	//Incremental lets VMap/VSlice containers reuse their previous encoding when
	//nothing in them changed, so a push re-encodes only the parts of the state
	//that moved. It engages only for containers whose element type is safe to
	//hand out by copy; see deeplyImmutable. Off by default.
	//
	//Must be set before SyncHandler, which is where containers are bound and
	//where this is read.
	//
	//It saves encoding work, not scanning work. encoding/json compacts whatever
	//a MarshalJSON returns and copies it into a fresh full-size buffer, so a
	//push stays O(state) in scanning however little it re-encodes: profiling the
	//incremental path puts 80.8% of it in encoding/json.appendCompact. Removing
	//that needs velox to own snapshot assembly rather than delegating to
	//json.Marshal, which is a larger change than this flag.
	Incremental bool `json:"-"`
	//VerifyIncremental re-marshals the whole state on every push with every
	//cache invalidated and fails the push if the result differs. It exists
	//because a stale cache is a silent divergence rather than a crash; keep it
	//on in tests. Expensive: it doubles the marshal.
	VerifyIncremental bool `json:"-"`
	//internal state
	initMut sync.Mutex
	initd   atomic.Bool
	connMut sync.Mutex
	conns   map[int64]*conn
	// transportFactory is a test seam for deterministic transport failures.
	transportFactory func(*http.Request) transport
	// dataOwned records that Data was assigned by velox itself (see
	// markDataOwned), whose buffers are fresh per call and safe to keep.
	dataOwned    bool
	ownedDataPtr uintptr
	data         struct {
		mut      sync.RWMutex
		id       string //data id != conn id
		bytes    []byte
		delta    []byte
		version  int64
		cleared  bool            // clients hold no document: state was null or never published
		patcher  mergePatcher    // owns the raw previous state and its merkle tree
		root     *mnode          // merkle root for the published state, nil when cleared
		prevRoot *mnode          // root at version-1, the base deltaFor projects from
		rootHash string          // opaque resume token for root
		history  *versionHistory // recent roots, so lagging clients get a patch
		// patchCache memoises v3 operation payloads by the base tree they apply
		// to, so N clients sharing a base cost one diff rather than N. It is
		// discarded whenever refresh publishes a new tree, which happens under
		// data.mut's write lock while readers are excluded.
		patchMut    sync.Mutex
		patchCache  map[string]json.RawMessage
		projections projectionCache
	}
	//caches holds every bound container, so VerifyIncremental can force an
	//uncached encoding to compare against.
	cacheMut sync.Mutex
	caches   []*jsonCache
	push     struct {
		mut        sync.Mutex
		ing        uint32
		queued     uint32
		generation atomic.Uint64
		refreshed  atomic.Uint64
	}
}

func (s *State) init() error {
	if s.initd.Load() {
		return nil
	}
	s.initMut.Lock()
	defer s.initMut.Unlock()
	if s.initd.Load() {
		return nil
	}
	if s.Throttle < MinThrottle {
		s.Throttle = DefaultThrottle
	}
	if s.WriteTimeout == 0 {
		s.WriteTimeout = DefaultWriteTimeout
	}
	if s.PingInterval == 0 {
		s.PingInterval = DefaultPingInterval
	}
	if s.MaxWebSocketMessageSize <= 0 {
		s.MaxWebSocketMessageSize = DefaultMaxWebSocketMessageSize
	}
	s.data.patcher.leafSize = s.MerkleLeafSize
	s.data.history = newVersionHistory(s.HistoryWindow, s.HistoryMaxNodes)
	if s.Data == nil {
		return fmt.Errorf("no data function provided")
	}
	s.data.patcher.ownsInput = s.ownsData()
	// Capture the generation before marshaling. A concurrent Push advances it,
	// leaving this initial snapshot stale for the push worker or subscriber.
	generation := s.push.generation.Load()
	//get initial JSON bytes and confirm gostruct is marshallable
	b, err := s.Data()
	// set data fields
	s.data.mut.Lock()
	// seed the merge patcher cache with the initial state. The patcher clones
	// the bytes it is handed, so the snapshot published below aliases that clone
	// rather than making a second one.
	if err == nil {
		_, err = s.data.patcher.patch(b)
		b = s.data.patcher.snapshot()
	}
	seeded := err == nil
	if err != nil {
		// Nothing usable was published, so treat clients as holding no document.
		// The first successful refresh then sends a full snapshot: diffing a
		// valid state against an empty patcher cache yields {}, which reports no
		// change and would strand every client on the empty document forever.
		log.Printf("velox: initial marshal failed: %s", err)
		b = nil
		s.data.cleared = true
		// Ensure the first subscriber retries Data even if no explicit Push
		// occurs between this failure and the connection attempt.
		s.push.generation.Add(1)
	}
	s.data.bytes = b
	id := make([]byte, 4)
	if n, _ := rand.Read(id); n > 0 {
		s.data.id = hex.EncodeToString(id)
	}
	s.data.version = 1
	if seeded {
		// Recorded after the version is assigned so the history's first entry
		// names the version clients will actually be told they hold.
		s.publishTree(true)
	}
	s.data.mut.Unlock()
	// set connection fields
	s.connMut.Lock()
	s.conns = map[int64]*conn{}
	s.connMut.Unlock()
	s.push.refreshed.Store(generation)
	s.initd.Store(true)
	return nil
}

func (s *State) self() *State {
	return s
}

// markDataOwned records that Data is velox's own marshaller, which allocates a
// fresh buffer on every call: json.Marshal builds its output from scratch even
// when containers hand back cached encodings. That lets the patcher keep the
// buffer as its snapshot instead of cloning a whole document per push. A
// MarshalFunc supplied by the caller may reuse its buffer, so it never gets
// this mark and keeps today's defensive copy.
func (s *State) markDataOwned() {
	s.dataOwned = true
	s.ownedDataPtr = reflect.ValueOf(s.Data).Pointer()
}

// ownsData re-checks the mark against the current Data, so a caller that
// swaps in its own function after construction quietly loses the hand-over
// rather than aliasing a buffer velox assumed was fresh. All Marshal closures
// share one code pointer, so swapping one for another keeps the mark.
func (s *State) ownsData() bool {
	return s.dataOwned && s.Data != nil && reflect.ValueOf(s.Data).Pointer() == s.ownedDataPtr
}

// incrementalEnabled reports whether containers may cache their encoding.
func (s *State) incrementalEnabled() bool {
	return s.Incremental
}

// registerCache records a bound container so its cache can be invalidated.
func (s *State) registerCache(c *jsonCache) {
	s.cacheMut.Lock()
	s.caches = append(s.caches, c)
	s.cacheMut.Unlock()
}

// invalidateCaches forces every container to re-encode on the next marshal.
func (s *State) invalidateCaches() {
	s.cacheMut.Lock()
	caches := s.caches
	s.cacheMut.Unlock()
	for _, c := range caches {
		c.invalidate()
	}
}

// verifyIncremental re-marshals with every cache invalidated and reports any
// disagreement with what the cached path produced. A mismatch means a container
// handed out a value that was mutated behind its back, which would otherwise
// surface as clients silently holding stale state.
//
// Comparing bytes is right here because both sides come from json.Marshal over
// the same data, which is deterministic down to map key order. It would stop
// being right if snapshots were ever assembled from the merkle tree instead:
// tree nodes are reused on semantic equality, so a reused node can hold
// stale-but-equivalent bytes — 1 where the state now says 1.0 — and the
// comparison would have to be semantic rather than byte-for-byte.
func (s *State) verifyIncremental(cached json.RawMessage) error {
	s.invalidateCaches()
	uncached, err := s.Data()
	if err != nil {
		return fmt.Errorf("verify marshal: %w", err)
	}
	if !bytes.Equal(cached, uncached) {
		return fmt.Errorf("incremental marshal diverged: cached %d bytes, uncached %d bytes", len(cached), len(uncached))
	}
	return nil
}

func (s *State) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := s.Handle(w, r)
	if err != nil {
		log.Printf("velox: serve: %s", err)
		var committed *responseCommittedError
		if errors.As(err, &committed) {
			return
		}
		var methodErr *methodNotAllowedError
		if errors.As(err, &methodErr) {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, methodErr.Error(), http.StatusMethodNotAllowed)
			return
		}
		var pathErr *invalidPathError
		if errors.As(err, &pathErr) {
			status := http.StatusBadRequest
			if pathErr.err == errSelectiveURL {
				status = http.StatusRequestURITooLong
			}
			http.Error(w, pathErr.Error(), status)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	conn.Wait()
}

// responseCommittedError marks failures after a transport has already
// committed the HTTP response or hijacked the connection.
type responseCommittedError struct {
	err error
}

func (e *responseCommittedError) Error() string { return e.err.Error() }
func (e *responseCommittedError) Unwrap() error { return e.err }

// methodNotAllowedError lets ServeHTTP preserve HTTP method semantics while
// callers of Handle still receive a regular error.
type methodNotAllowedError struct{}

func (*methodNotAllowedError) Error() string { return "sync requires GET" }

type invalidPathError struct{ err error }

func (e *invalidPathError) Error() string { return e.err.Error() }

func (state *State) Handle(w http.ResponseWriter, r *http.Request) (Conn, error) {
	if err := state.init(); err != nil {
		return nil, fmt.Errorf("init: %w", err)
	}
	if r.Method != http.MethodGet {
		return nil, &methodNotAllowedError{}
	}
	query := r.URL.Query()
	version := int64(0)
	baseHash := ""
	//matching id, allow user to pick version. A mismatched id means a different
	//state object — a restarted server, or another instance — so the client's
	//version and resume token are meaningless and it takes a full snapshot.
	if id := query.Get("id"); id != "" && id == state.data.id {
		if v, err := strconv.ParseInt(query.Get("v"), 10, 64); err == nil && v > 0 {
			version = v
		}
		if hash := query.Get("h"); validRootHash(hash) {
			baseHash = hash
		}
	}
	//protocol negotiation: absent or older than 3 is served v2 unchanged
	proto := 0
	if p, err := strconv.Atoi(query.Get("p")); err == nil && p > 0 {
		proto = min(p, ProtoVersion)
	}
	path := query.Get("path")
	if (path != "" || query.Has("paths")) && len(r.URL.RequestURI()) > maxSelectiveURL {
		return nil, &invalidPathError{errSelectiveURL}
	}
	var pathParts []any
	var paths []string
	var pathSets [][]any
	if query.Has("paths") {
		if path != "" || proto < 3 {
			return nil, &invalidPathError{fmt.Errorf("velox: multiple paths require protocol v3 and no single path")}
		}
		requested, err := decodeSyncPaths(query.Get("paths"))
		if err != nil {
			return nil, &invalidPathError{fmt.Errorf("velox: invalid paths: %w", err)}
		}
		paths, pathSets, err = parseSyncPaths(requested)
		if err != nil {
			return nil, &invalidPathError{err}
		}
	}
	if path != "" {
		if proto < 3 {
			return nil, &invalidPathError{fmt.Errorf("velox: selective sync requires protocol v3")}
		}
		var err error
		pathParts, err = parseSyncPath(path)
		if err != nil {
			return nil, &invalidPathError{err}
		}
	}
	//set initial connection state
	conn := newConn(atomic.AddInt64(&connectionID, 1), r.RemoteAddr, state, version, proto, baseHash)
	if path != "" {
		conn.path = path
		conn.selectionKey = path
		conn.selection = compilePaths([][]any{pathParts})
	} else if len(paths) != 0 {
		conn.setPaths(paths, pathSets, query.Get("pa") == "1")
	}
	//attempt connection over transport
	//(negotiate websockets / start eventsource emitter)
	//return when connected
	if err := conn.connect(w, r); err != nil {
		return nil, fmt.Errorf("velox connection failed: %w", err)
	}
	//hand over to state to keep in sync
	if err := state.subscribe(conn); err != nil {
		conn.Close()
		conn.Wait()
		return nil, &responseCommittedError{err: fmt.Errorf("velox initial refresh failed: %w", err)}
	}
	//do an initial push only to this client
	conn.Push()
	//pass connection to user
	return conn, nil
}

// ID uniquely identifies this state object
func (s *State) ID() string {
	s.data.mut.RLock()
	defer s.data.mut.RUnlock()
	return s.data.id
}

// Version of this state object (when the underlying struct is
// and a Push is performed, this version number is incremented).
// refresh writes version under data.mut, so reads must be guarded.
func (s *State) Version() int64 {
	s.data.mut.RLock()
	defer s.data.mut.RUnlock()
	return s.data.version
}

func (s *State) subscribe(conn *conn) error {
	// Insert first, then repair an idle-stale cache if necessary. Push marks
	// the cache stale synchronously, so a push racing this insertion is either
	// observed here or treats this connection as active itself.
	conn.waiter.Add(1)
	s.connMut.Lock()
	s.conns[conn.id] = conn
	s.connMut.Unlock()

	var changed bool
	if s.cacheStale() {
		s.push.mut.Lock()
		var err error
		changed, err = s.refreshStale()
		s.push.mut.Unlock()
		if err != nil {
			s.connMut.Lock()
			delete(s.conns, conn.id)
			s.connMut.Unlock()
			conn.waiter.Done()
			return err
		}
	}
	if changed {
		s.pushConnections(conn)
	}
	//and then unsubscribe on close
	go func() {
		<-conn.connectedCh //this unblocks before wait
		s.connMut.Lock()
		delete(s.conns, conn.id)
		s.connMut.Unlock()
		conn.waiter.Done()
	}()
	return nil
}

// NumConnections currently active
func (s *State) NumConnections() int {
	s.connMut.Lock()
	n := len(s.conns)
	s.connMut.Unlock()
	return n
}

// Push the changes from this object to all connected clients.
// Push is thread-safe and is throttled so it can be called
// with abandon. Returns false if a Push is already in progress.
func (s *State) Push() bool {
	if s.Data == nil {
		return false
	}
	// Publish staleness before starting the worker so a subscriber racing an
	// idle push cannot send the previous cached snapshot.
	s.push.generation.Add(1)
	return s.startPush()
}

// startPush schedules work for an already-recorded generation. It is also
// used to drain the coalesced queue without inventing another stale state.
func (s *State) startPush() bool {
	//attempt to mark state as 'pushing'
	if atomic.CompareAndSwapUint32(&s.push.ing, 0, 1) {
		if s.Debug {
			log.Printf("velox: Push() starting new push")
		}
		go s.gopush()
		return true
	}
	//if already pushing, mark queued
	if s.Debug {
		log.Printf("velox: Push() already pushing, marking queued")
	}
	atomic.StoreUint32(&s.push.queued, 1)
	return false
}

// non-blocking push
func (s *State) gopush() {
	s.init()
	s.push.mut.Lock()
	var t0 time.Time
	//queue cleanup
	defer func() {
		var wait time.Duration
		// Active pushes are throttled. Idle pushes return immediately.
		if !t0.IsZero() {
			tdelta := time.Since(t0)
			wait = s.Throttle - tdelta
		}
		// Throttling is enforced by push.ing; push.mut only serialises cache
		// refreshes and must not block new subscribers during the sleep.
		s.push.mut.Unlock()
		if wait > 0 {
			time.Sleep(wait)
		}
		//push complete
		atomic.StoreUint32(&s.push.ing, 0)
		//if queued, auto-push again
		if atomic.CompareAndSwapUint32(&s.push.queued, 1, 0) {
			s.startPush()
		}
	}()
	if s.NumConnections() == 0 {
		return
	}
	if s.cacheStale() {
		t0 = time.Now()
	}
	changed, err := s.refreshStale()
	if err != nil {
		log.Printf("velox: refresh failed: %s", err)
		return
	}
	if changed {
		s.pushConnections(nil)
	}
	//defered cleanup()
}

// refreshStale refreshes at most once for all Push calls observed before it.
// A Push racing Data sets stale again and is handled by the queued worker.
// The caller must hold push.mut.
func (s *State) refreshStale() (changed bool, err error) {
	generation := s.push.generation.Load()
	if s.push.refreshed.Load() == generation {
		return false, nil
	}
	changed, err = s.refresh()
	if err == nil {
		// Publish freshness only after refresh has published the cache. If a
		// Push raced the marshal, generation has advanced and remains stale.
		s.push.refreshed.Store(generation)
	}
	return changed, err
}

func (s *State) cacheStale() bool {
	return s.push.refreshed.Load() != s.push.generation.Load()
}

// pushConnections schedules out-of-date connections without holding any lock
// across network I/O. except is used for a new subscriber whose initial Push
// is performed synchronously by Handle.
func (s *State) pushConnections(except *conn) {
	s.data.mut.RLock()
	dversion := s.data.version
	s.data.mut.RUnlock()
	s.connMut.Lock()
	conns := make([]*conn, 0, len(s.conns))
	for _, c := range s.conns {
		if c != except {
			conns = append(conns, c)
		}
	}
	s.connMut.Unlock()
	for _, c := range conns {
		go func() {
			if c.Version() != dversion {
				c.Push()
			}
		}()
	}
}

// refresh synchronously updates the marshaled state and merge-patch cache.
// The caller is responsible for serialising refreshes with push.mut.
func (s *State) refresh() (changed bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			changed = false
			err = fmt.Errorf("data panic: %v", recovered)
		}
	}()
	//calculate new json state
	newBytes, err := s.Data()
	if err != nil {
		return false, err
	}
	if s.Incremental && s.VerifyIncremental {
		if err := s.verifyIncremental(newBytes); err != nil {
			return false, err
		}
	}
	if s.Debug {
		log.Printf("velox: gopush marshaled %d bytes", len(newBytes))
	}
	s.data.mut.Lock()
	defer s.data.mut.Unlock()
	// Re-checked every refresh: Data is a public field and may have been
	// swapped for a function whose buffers velox must not keep.
	s.data.patcher.ownsInput = s.ownsData()
	changed = false
	// rebuilt records whether the patcher ran, which is when the merkle tree it
	// owns has moved on and the published tree needs to catch up. That is not
	// the same as changed: a semantically equal but differently encoded state
	// rebuilds the tree while reporting no change.
	rebuilt := false
	if isJSONNull(newBytes) {
		// special case, clear data
		s.data.bytes = nil
		s.data.delta = nil
		s.data.cleared = true
		changed = true
	} else if s.data.bytes != nil && s.data.patcher.prev != nil && bytes.Equal(newBytes, s.data.bytes) {
		if s.Debug {
			log.Printf("velox: gopush no change detected")
		}
	} else {
		// Advancing the tree is the diff: reused nodes mean equality. Neither
		// protocol's patch is walked here — v3 operations come from opsFor and
		// the v2 projection from deltaFor, each on demand and memoised — so a
		// push pays for the build alone.
		hadPrev := s.data.patcher.prev != nil
		prevTree := s.data.patcher.tree
		root, err := s.data.patcher.advance(newBytes)
		if err != nil {
			return false, fmt.Errorf("create-patch: %w", err)
		}
		rebuilt = true
		if s.data.cleared {
			// Clients have no document to patch after a null state. Publish the
			// restored object as a full snapshot, even if it matches the cache
			// from before the clear.
			s.data.bytes = s.data.patcher.snapshot()
			s.data.delta = nil
			s.data.prevRoot = nil
			s.data.cleared = false
			changed = true
		} else {
			// ensure non-nil after the new state has been validated
			if s.data.bytes == nil {
				s.data.bytes = []byte(`{}`)
			}
			// A changed state builds a new root; a semantically-equal one, even
			// re-encoded, reuses the previous node by pointer.
			if hadPrev && root != prevTree {
				s.data.delta = nil
				s.data.prevRoot = prevTree
				s.data.bytes = s.data.patcher.snapshot()
				changed = true
				if s.Debug {
					log.Printf("velox: gopush changed, version=%d", s.data.version+1)
				}
			} else if s.Debug {
				log.Printf("velox: gopush no change detected")
			}
		}
	}
	// bump if changed
	if changed {
		s.data.version++
	}
	if isJSONNull(newBytes) {
		s.clearTree()
	} else if rebuilt {
		s.publishTree(changed)
	}
	return changed, nil
}

// publishTree captures whatever tree the patcher last built as the published
// one. The caller must hold data.mut for writing, which is also what makes
// discarding the patch cache safe: readers computing patches hold the read lock,
// so no reader can be mid-lookup against the tree being replaced.
func (s *State) publishTree(record bool) {
	if s.data.history == nil {
		// refresh is reachable without init on internal paths, so the history is
		// created on demand rather than depending on initialisation order.
		s.data.history = newVersionHistory(s.HistoryWindow, s.HistoryMaxNodes)
	}
	s.data.root = s.data.patcher.tree
	s.data.rootHash = rootHash(s.data.root)
	if record {
		s.data.history.record(s.data.version, s.data.root, s.data.patcher.created, time.Now())
	}
	s.discardPatchCache()
}

// clearTree marks clients as holding no document, which is what a null state
// means. There is nothing for a later client to resume against, so no history
// entry is recorded and every client takes a full snapshot.
func (s *State) clearTree() {
	s.data.root = nil
	s.data.rootHash = ""
	s.data.prevRoot = nil
	s.discardPatchCache()
}

// deltaFor returns the RFC 7386 merge patch carrying version-1 to the current
// version, computed on first use and memoised until the next publish. Pushes
// used to walk this projection eagerly whether or not any v2 client was
// connected; now a v3-only fleet never pays for it, and it runs outside the
// write-locked section either way. The caller must hold data.mut for reading.
func (s *State) deltaFor() []byte {
	s.data.patchMut.Lock()
	defer s.data.patchMut.Unlock()
	if s.data.delta != nil {
		return s.data.delta
	}
	if s.data.prevRoot == nil || s.data.root == nil {
		return nil
	}
	ops, err := diffTrees(s.data.prevRoot, s.data.root, false)
	if err != nil {
		if s.Debug {
			log.Printf("velox: v2 delta failed: %s", err)
		}
		return nil
	}
	delta, err := mergePatchFromOps(ops)
	if err != nil {
		if s.Debug {
			log.Printf("velox: v2 delta failed: %s", err)
		}
		return nil
	}
	s.data.delta = delta
	return delta
}

func (s *State) discardPatchCache() {
	s.data.patchMut.Lock()
	s.data.patchCache = nil
	s.data.projections = projectionCache{}
	s.data.patchMut.Unlock()
}

// opsFor returns the protocol v3 operation payload carrying the tree named by
// baseHash to the published one, memoised so that N connections sharing a base
// version cost one diff rather than N. The caller must hold data.mut for
// reading, which pins the tree the cache is keyed against.
//
// It reports false when the base is unknown — the client is beyond the history
// window, or the server restarted — leaving the caller to send a full snapshot.
func (s *State) opsFor(baseHash string) (json.RawMessage, bool) {
	if !validRootHash(baseHash) || s.data.root == nil || baseHash == s.data.rootHash {
		return nil, false
	}
	// Do the authoritative history lookup before touching patchCache. Clients
	// send this value in a query parameter; caching misses gave every random
	// token a permanent map entry until the next publish.
	base, ok := s.data.history.find(baseHash)
	if !ok {
		return nil, false
	}
	s.data.patchMut.Lock()
	defer s.data.patchMut.Unlock()
	if payload, ok := s.data.patchCache[baseHash]; ok {
		return payload, payload != nil
	}
	if s.data.patchCache == nil {
		s.data.patchCache = map[string]json.RawMessage{}
	}
	payload, err := s.buildOps(base)
	if err != nil && s.Debug {
		log.Printf("velox: v3 diff from %s failed: %s", baseHash, err)
	}
	// Only retained bases reach this point, so every cache entry is bounded by
	// the configured history rather than by attacker-controlled query strings.
	s.data.patchCache[baseHash] = payload
	return payload, payload != nil
}

func (s *State) buildOps(base *mnode) (json.RawMessage, error) {
	ops, err := diffTrees(base, s.data.root, true)
	if err != nil {
		return nil, err
	}
	return json.Marshal(ops)
}

func isJSONNull(data []byte) bool {
	i := 0
	for i < len(data) && isJSONSpace(data[i]) {
		i++
	}
	if len(data)-i < len("null") || !bytes.Equal(data[i:i+len("null")], []byte("null")) {
		return false
	}
	i += len("null")
	for i < len(data) && isJSONSpace(data[i]) {
		i++
	}
	return i == len(data)
}

func isJSONSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n':
		return true
	default:
		return false
	}
}
