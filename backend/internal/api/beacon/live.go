package beacon

import (
	"crypto/rand"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/litescope/backend/internal/decoder"
	"github.com/litescope/backend/internal/store"
)

const (
	eventPacket = "packetObservation"
	eventNode   = "nodeUpdate"

	sendBuffer       = 256
	maxSubscriptions = 16
	maxMessageBytes  = 16 << 10 // a subscribe may list many IATA codes
	pingInterval     = 30 * time.Second
	readTimeout      = 75 * time.Second
	writeTimeout     = 10 * time.Second
)

// hub fans events out to Beacon clients. It is separate from the web UI's hub
// because this protocol is two-way: clients subscribe with filters and expect
// replies, including to application-level pings.
type hub struct {
	upgrader websocket.Upgrader
	mu       sync.Mutex
	clients  map[*client]bool
}

type client struct {
	conn *websocket.Conn
	send chan []byte
	done chan struct{}
	lag  atomic.Int64 // events dropped since the last "lagged" notice

	mu          sync.Mutex
	subs        map[string]subscription
	resolvePath bool
}

type subscription struct {
	IATAs        []string `json:"iatas"`
	RegionIDs    []string `json:"regionIds"`
	RegionSlugs  []string `json:"regionSlugs"`
	PayloadTypes []int    `json:"payloadTypes"`
	RouteTypes   []int    `json:"routeTypes"`
	ObserverIDs  []string `json:"observerIds"`
	Events       []string `json:"events"`
}

type clientMessage struct {
	Type           string        `json:"type"`
	ID             string        `json:"id"`
	SubscriptionID string        `json:"subscriptionId"`
	Scope          *subscription `json:"scope"`
	ResolvePath    bool          `json:"resolvePath"`
}

// event carries what subscriptions filter on and its two encodings; body with
// resolved paths is built only if some client asked for it.
type event struct {
	name        string
	iatas       []string
	payloadType int
	routeType   int
	observerID  string
	data        func(resolved bool) any
}

func newHub(checkOrigin func(*http.Request) bool) *hub {
	return &hub{
		clients:  make(map[*client]bool),
		upgrader: websocket.Upgrader{CheckOrigin: checkOrigin, ReadBufferSize: 1024, WriteBufferSize: 4096},
	}
}

func (h *hub) active() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients) > 0
}

func (h *hub) serve(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("beacon ws upgrade: %v", err)
		return
	}
	c := &client{conn: conn, send: make(chan []byte, sendBuffer), done: make(chan struct{}), subs: make(map[string]subscription)}
	c.reply(map[string]any{"type": "hello", "serverTime": time.Now().UnixMilli(), "connectionId": rand.Text()})
	h.mu.Lock()
	h.clients[c] = true
	h.mu.Unlock()
	go c.writePump()
	go func() {
		c.readPump()
		h.mu.Lock()
		delete(h.clients, c)
		h.mu.Unlock()
		close(c.done)
	}()
}

// broadcast queues e for every client subscribed to it, encoding each variant
// at most once. A client that can't keep up loses events, not the connection.
func (h *hub) broadcast(e event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var bodies [2][]byte
	for c := range h.clients {
		wants, resolved := c.wants(e)
		if !wants {
			continue
		}
		i := 0
		if resolved {
			i = 1
		}
		if bodies[i] == nil {
			b, err := json.Marshal(map[string]any{"v": 1, "type": "event", "event": e.name, "data": e.data(resolved)})
			if err != nil {
				log.Printf("beacon ws encode: %v", err)
				return
			}
			bodies[i] = b
		}
		select {
		case c.send <- bodies[i]:
		default:
			c.lag.Add(1)
		}
	}
}

func (c *client) wants(e event) (wants, resolved bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.subs {
		if s.matches(e) {
			return true, c.resolvePath
		}
	}
	return false, false
}

func (s subscription) matches(e event) bool {
	if len(s.Events) > 0 && !slices.Contains(s.Events, e.name) {
		return false
	}
	if len(s.IATAs) == 0 {
		if len(s.RegionIDs)+len(s.RegionSlugs) > 0 {
			return false // only region groups, and this server has none
		}
	} else if !slices.ContainsFunc(e.iatas, func(i string) bool { return slices.Contains(s.IATAs, i) }) {
		return false
	}
	if e.name != eventPacket {
		return true
	}
	return (len(s.PayloadTypes) == 0 || slices.Contains(s.PayloadTypes, e.payloadType)) &&
		(len(s.RouteTypes) == 0 || slices.Contains(s.RouteTypes, e.routeType)) &&
		(len(s.ObserverIDs) == 0 || slices.Contains(s.ObserverIDs, e.observerID))
}

// reply queues a control message, waiting for room unless the client is gone.
func (c *client) reply(m map[string]any) {
	m["v"] = 1
	b, _ := json.Marshal(m)
	select {
	case c.send <- b:
	case <-time.After(writeTimeout):
	}
}

func (c *client) writePump() {
	ticker := time.NewTicker(pingInterval)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()
	write := func(kind int, b []byte) bool {
		c.conn.SetWriteDeadline(time.Now().Add(writeTimeout)) //nolint:errcheck
		return c.conn.WriteMessage(kind, b) == nil
	}
	for {
		select {
		case b := <-c.send:
			if !write(websocket.TextMessage, b) {
				return
			}
			// Drops only happen with a full buffer, so there is always a write
			// after one to carry the notice. The app reloads its lists on it.
			if n := c.lag.Swap(0); n > 0 {
				notice, _ := json.Marshal(map[string]any{"v": 1, "type": "lagged", "droppedCount": n, "since": time.Now().UnixMilli()})
				if !write(websocket.TextMessage, notice) {
					return
				}
			}
		case <-ticker.C:
			if !write(websocket.PingMessage, nil) {
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *client) readPump() {
	c.conn.SetReadLimit(maxMessageBytes)
	extend := func(string) error { return c.conn.SetReadDeadline(time.Now().Add(readTimeout)) }
	extend("") //nolint:errcheck
	c.conn.SetPongHandler(extend)
	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		extend("") //nolint:errcheck
		var m clientMessage
		if json.Unmarshal(raw, &m) == nil {
			c.handle(m)
		}
	}
}

func (c *client) handle(m clientMessage) {
	switch m.Type {
	case "ping":
		c.reply(map[string]any{"type": "pong", "id": m.ID})
	case "configure":
		c.mu.Lock()
		c.resolvePath = m.ResolvePath
		c.mu.Unlock()
		// Repeats and observer keys are never sent, so they are reported as off.
		c.reply(map[string]any{"type": "configured", "id": m.ID, "resolvePath": m.ResolvePath, "includeObserverKey": false, "includeRepeats": false})
	case "subscribe":
		if m.Scope == nil {
			return
		}
		id := rand.Text()
		c.mu.Lock()
		full := len(c.subs) >= maxSubscriptions
		if !full {
			c.subs[id] = *m.Scope
		}
		c.mu.Unlock()
		if !full {
			c.reply(map[string]any{"type": "subscribed", "id": m.ID, "subscriptionId": id})
		}
	case "unsubscribe":
		c.mu.Lock()
		delete(c.subs, m.SubscriptionID)
		c.mu.Unlock()
		c.reply(map[string]any{"type": "unsubscribed", "id": m.ID, "subscriptionId": m.SubscriptionID})
	}
}

type livePacket struct {
	PayloadType        int    `json:"payloadType"`
	PayloadTypeName    string `json:"payloadTypeName"`
	RouteType          int    `json:"routeType"`
	RouteTypeName      string `json:"routeTypeName"`
	IsFirstObservation bool   `json:"isFirstObservation"`
	ObservationCount   int    `json:"observationCount"`
	Scope              string `json:"scope,omitempty"`
	Summary            string `json:"summary,omitempty"`
}

// PublishPackets sends one event per observation newer than afterObsID. It must
// run on the goroutine that calls AddTxBatch, with that call's results and the
// observation watermark from before it.
func (b *API) PublishPackets(txs []*store.Tx, afterObsID int64) {
	if !b.hub.active() {
		return
	}
	for _, tx := range txs {
		p := tx.Snapshot()
		packet := livePacket{
			PayloadType: tx.PayloadType, PayloadTypeName: decoder.PayloadName(tx.PayloadType),
			RouteType: tx.RouteType, RouteTypeName: routeName(tx.RouteType),
			ObservationCount: observationCount(tx), Scope: tx.BestObservation().BestScope, Summary: packetSummaryText(tx),
		}
		for i, o := range p.Obs {
			if o.ID <= afterObsID {
				continue
			}
			packet := packet
			packet.IsFirstObservation = i == 0
			b.hub.broadcast(event{
				name: eventPacket, iatas: []string{o.ObserverIATA}, payloadType: tx.PayloadType, routeType: tx.RouteType, observerID: o.ObserverID,
				data: func(resolved bool) any {
					obs := newObservation(o, tx.FirstSeenMs)
					if resolved {
						obs.ResolvedPath = b.resolver.path(o.Path)
						if f, ok := splitFrame(tx.RawHex); ok {
							obs.ResolvedSource, obs.ResolvedDestination = b.resolver.endpoints(parsePayload(f, tx.Decoded()))
						}
					}
					return map[string]any{"packetHash": tx.Hash, "packet": packet, "observation": obs}
				},
			})
		}
	}
}

// PublishNodes sends an event for every node replaced since the previous call
// (the store swaps in a new *Node on change). Call it from one goroutine, after
// each metadata refresh; the first call only records the starting point.
func (b *API) PublishNodes() {
	current := make(map[string]*store.Node)
	var changed []*store.Node
	for _, n := range b.store.Nodes() {
		current[n.PubKey] = n
		if b.published != nil && b.published[n.PubKey] != n {
			changed = append(changed, n)
		}
	}
	b.published = current
	if len(changed) == 0 || !b.hub.active() {
		return
	}
	heard, observers := b.nodeRegions(), b.store.ObserverNodePubKeys()
	for _, n := range changed {
		code, name := nodeType(n.Role)
		// Regions are left out: the app reloads its whole list when they differ
		// from the row it has.
		data := map[string]any{
			"nodeId": n.PubKey, "publicKey": n.PubKey, "name": n.Name, "nodeType": code, "nodeTypeName": name,
			"lat": n.Lat, "lng": n.Lon, "lastSeen": parseMs(n.LastSeen), "stale": time.Since(time.UnixMilli(parseMs(n.LastSeen))) > staleAfter,
			"isObserver": observers[n.PubKey], "isPoller": false,
		}
		if n.LastScope != "" {
			data["defaultScope"] = n.LastScope
		}
		b.hub.broadcast(event{name: eventNode, iatas: heard[n.PubKey], data: func(bool) any { return data }})
	}
}
