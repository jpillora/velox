package velox

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Conn represents a single live connection being synchronised.
// ID is current set to the connection's remote address.
type Conn interface {
	ID() string
	Connected() bool
	Wait()
	Push()
	Close() error
}

type conn struct {
	transport   transport
	state       *State
	connected   atomic.Bool
	connectedAt time.Time
	connectedCh chan struct{}
	waiter      sync.WaitGroup
	id          int64
	addr        string
	first       uint32
	pushing     uint32
	queued      uint32
	sendVerMut  sync.Mutex // serialises send, protects version and baseHash
	version     int64
	// proto is the protocol the client asked for. Anything below 3 — including
	// a client that asked for nothing — is served v2 unchanged.
	proto int
	// baseHash is the opaque root the client currently holds. It survives a
	// reconnect because the client sends it back as the "h" query parameter,
	// which is what turns a page reload into a patch instead of a snapshot.
	baseHash     string
	path         string
	paths        []string
	selection    pathTree
	selectionKey string
	shortAck     bool
}

func newConn(id int64, addr string, state *State, version int64, proto int, baseHash string) *conn {
	return &conn{
		connectedCh: make(chan struct{}),
		id:          id,
		addr:        addr,
		state:       state,
		version:     version,
		proto:       proto,
		baseHash:    baseHash,
	}
}

func (c *conn) setPaths(paths []string, parts [][]any, shortAck bool) {
	c.paths = paths
	c.selection = compilePaths(parts)
	encoded, _ := json.Marshal(paths)
	c.selectionKey = "paths:" + string(encoded)
	c.shortAck = shortAck
}

// ID of this connection
func (c *conn) ID() string {
	return strconv.FormatInt(c.id, 10)
}

// Status of this connection, should be true initially, then false after Wait().
func (c *conn) Connected() bool {
	return c.connected.Load()
}

// Read the current version
func (c *conn) Version() int64 {
	c.sendVerMut.Lock()
	defer c.sendVerMut.Unlock()
	return c.version
}

// Wait will block until the connection is closed and nothing is still writing
// to it. The HTTP handler must not return until this returns.
func (c *conn) Wait() {
	c.waiter.Wait()
	c.transport.drain()
}

// Force close the connection.
func (c *conn) Close() error {
	return c.transport.close()
}

// connect using the provided transport
// and block until connection is ready
func (c *conn) connect(w http.ResponseWriter, r *http.Request) error {
	//choose transport
	if c.state.transportFactory != nil {
		c.transport = c.state.transportFactory(r)
	} else if r.Header.Get("Accept") == "text/event-stream" {
		c.transport = &eventSourceTransport{writeTimeout: c.state.WriteTimeout}
	} else if r.Header.Get("Upgrade") == "websocket" {
		c.transport = &websocketsTransport{
			writeTimeout:   c.state.WriteTimeout,
			maxMessageSize: c.state.MaxWebSocketMessageSize,
			checkOrigin:    c.state.CheckOrigin,
		}
	} else {
		return fmt.Errorf("invalid sync request")
	}
	//non-blocking connect to client over set transport
	if err := c.transport.connect(w, r); err != nil {
		return err
	}
	//initial ping
	if err := c.send(&Update{Ping: true}); err != nil {
		c.transport.close()
		//nobody reaches conn.Wait() on this path, so drain here instead
		c.transport.drain()
		return &responseCommittedError{err: fmt.Errorf("failed to send initial event: %w", err)}
	}
	//successfully connected
	c.connected.Store(true)
	c.connectedAt = time.Now()
	c.waiter.Add(1)
	//while connected, ping loop (every 25s, browser timesout after 30s)
	go func() {
		for {
			select {
			case <-time.After(c.state.PingInterval):
				if err := c.send(&Update{Ping: true}); err != nil {
					goto disconnected
				}
			case <-c.connectedCh:
				goto disconnected
			}
		}
	disconnected:
		c.connected.Store(false)
		c.Close()
		//unblock waiters
		c.waiter.Done()
	}()
	//non-blocking wait on connection
	go func() {
		//log error?
		c.transport.wait()
		close(c.connectedCh)
	}()
	//now connected, consumer can connection.Wait()
	return nil
}

// Push will the current state only to this client.
// Blocks until push is complete.
func (c *conn) Push() {
	if c.state.Debug {
		log.Printf("velox: conn[%d] Push() called, connVersion=%d", c.id, c.Version())
	}
	//attempt to mark state as 'pushing'
	if !atomic.CompareAndSwapUint32(&c.pushing, 0, 1) {
		//if already pushing, mark queued
		if c.state.Debug {
			log.Printf("velox: conn[%d] Push() already pushing, marking queued", c.id)
		}
		atomic.StoreUint32(&c.queued, 1)
		return
	}
	defer func() {
		//no longer pushing
		atomic.StoreUint32(&c.pushing, 0)
		//queued? dequeue and push again
		if atomic.CompareAndSwapUint32(&c.queued, 1, 0) {
			c.Push() //within same goroutine
		}
	}()
	//current state data
	d := &c.state.data
	d.mut.RLock()
	// v3 asks the root hash as well as the version. They agree in normal
	// operation, but a client whose stored version survived while its root did
	// not would otherwise be judged current on the version alone and left
	// stranded with nothing sent to it.
	current := c.Version() == d.version
	var selected json.RawMessage
	selectedRoot := ""
	if c.selection != nil {
		p := c.state.projectionFor(c.selectionKey, c.selection, c.path != "")
		if p.err != nil {
			d.mut.RUnlock()
			log.Printf("velox: selective sync failed: %s", p.err)
			c.Close()
			return
		}
		selected, selectedRoot = p.body, p.root
	}
	if c.proto >= 3 {
		root := d.rootHash
		if c.selection != nil {
			root = selectedRoot
		}
		current = current && c.baseHash == root
	}
	if current {
		d.mut.RUnlock()
		if c.state.Debug {
			log.Printf("velox: conn[%d] already at version %d, skipping", c.id, d.version)
		}
		return
	}
	update := &Update{Version: d.version}
	if c.selection != nil {
		update.Path = c.path
		if c.shortAck && atomic.LoadUint32(&c.first) != 0 {
			update.PathsAck = true
		} else {
			update.Paths = c.paths
		}
		update.Root = selectedRoot
		if c.baseHash == selectedRoot && string(selected) != "null" {
			update.Base = c.baseHash
			update.Ops = json.RawMessage(`[]`)
		} else {
			update.Body = selected
		}
	}
	//first push? include id
	if atomic.CompareAndSwapUint32(&c.first, 0, 1) {
		update.ID = d.id
		if c.proto >= 3 {
			update.Proto = ProtoVersion
		}
	}
	//choose optimal update (send the smallest)
	if c.selection != nil {
		// A selective connection only sends the selected object. Its root is
		// scoped to the path, so full-document operations cannot apply to it.
	} else if c.proto >= 3 {
		update.Root = d.rootHash
		//under v3 the root hash, not the version, says where a client is. A state
		//that changes and changes back returns to a root some client already
		//holds, and that client needs nothing but the version to catch up —
		//comparing versions instead would call it stale and resend the document.
		if c.baseHash != "" && c.baseHash == d.rootHash {
			update.Base = c.baseHash
			update.Ops = json.RawMessage(`[]`)
		} else if ops, ok := c.state.opsFor(c.baseHash); ok && len(ops) < len(d.bytes) {
			//a client whose base is still retained gets operations against it,
			//however many versions behind it has fallen; anything else, including
			//a base evicted from the history, falls back to the whole document
			update.Base = c.baseHash
			update.Ops = ops
		} else {
			update.Body = d.bytes
		}
	} else if c.Version() == (d.version-1) && len(d.bytes) > 0 {
		//the v2 projection is computed on first use and memoised; a nil delta
		//means there is no expressible patch and the snapshot goes instead
		if delta := c.state.deltaFor(); delta != nil && len(delta) < len(d.bytes) {
			update.Delta = true
			update.Body = delta
		} else {
			update.Delta = false
			update.Body = d.bytes
		}
	} else {
		update.Delta = false
		update.Body = d.bytes
	}
	d.mut.RUnlock()
	//unlock data and send!
	if c.state.Debug {
		log.Printf("velox: conn[%d] sending version=%d delta=%v bodyLen=%d", c.id, update.Version, update.Delta, len(update.Body))
	}
	if err := c.send(update); err != nil {
		log.Printf("velox: send failed: %s", err)
		c.Close()
		return
	}
}

// send to connection, ensure only 1 concurrent sender
func (c *conn) send(upd *Update) error {
	c.sendVerMut.Lock()
	defer c.sendVerMut.Unlock()
	//send (transports responsiblity to enforce timeouts)
	if err := c.transport.send(upd); err != nil {
		return err
	}
	// Pings are transport keepalives, not state updates. Treating their omitted
	// version as zero used to make every ping reset this connection's progress,
	// which disables v2 deltas and causes redundant v3 replays on the next Push.
	if !upd.Ping {
		c.version = upd.Version
		// A v3 clear deliberately carries an empty root. It must replace the
		// old base just as a non-empty root does; retaining it would make the
		// next restored document patch against a tree the client cleared.
		if c.proto >= 3 {
			c.baseHash = upd.Root
		}
	}
	return nil
}
