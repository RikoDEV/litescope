package beacon

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/litescope/backend/internal/decoder"
	"github.com/litescope/backend/internal/store"
)

// Neighbours come from the last day of traffic, the same window (and so the
// same cached result) as the web map's links layer.
const neighborHours = 24

const staleAfter = 24 * time.Hour

type nodeIATA struct {
	IATA string `json:"iata"`
}

type nodeSummary struct {
	ID                 string     `json:"id"`
	PublicKey          string     `json:"publicKey"`
	Name               string     `json:"name"`
	NodeType           int        `json:"nodeType"`
	NodeTypeName       string     `json:"nodeTypeName"`
	Lat                *float64   `json:"lat"`
	Lng                *float64   `json:"lng"`
	LastSeen           int64      `json:"lastSeen,omitempty"`
	Stale              bool       `json:"stale"`
	IATAs              []nodeIATA `json:"iatas"`
	IsObserver         bool       `json:"isObserver"`
	IsPoller           bool       `json:"isPoller"`
	DefaultScope       string     `json:"defaultScope,omitempty"`
	KnownNeighborCount int        `json:"knownNeighborCount"`
	NeighborIDs        []string   `json:"neighborIds,omitempty"`
}

type nodeDetail struct {
	nodeSummary
	FirstSeen    int64 `json:"firstSeen,omitempty"`
	LastAdvertAt int64 `json:"lastAdvertAt,omitempty"`
}

type nodeNeighbor struct {
	ID               string   `json:"id"`
	PublicKey        string   `json:"publicKey"`
	Name             string   `json:"name"`
	NodeType         int      `json:"nodeType"`
	NodeTypeName     string   `json:"nodeTypeName"`
	Lat              float64  `json:"lat"`
	Lng              float64  `json:"lng"`
	LastSeen         int64    `json:"lastSeen,omitempty"`
	ObservationCount int      `json:"observationCount"`
	SNR              *float64 `json:"snr,omitempty"`
}

func nodeType(role string) (int, string) {
	switch role {
	case "companion":
		return 1, "companion"
	case "repeater":
		return 2, "repeater"
	case "room":
		return 3, "room_server"
	case "sensor":
		return 4, "sensor"
	default:
		return 0, "unknown"
	}
}

func parseMs(s string) int64 {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

func newNodeSummary(n *store.Node, regions []string, isObserver bool) nodeSummary {
	code, name := nodeType(n.Role)
	last := parseMs(n.LastSeen)
	s := nodeSummary{
		ID: n.PubKey, PublicKey: n.PubKey, Name: n.Name, NodeType: code, NodeTypeName: name,
		Lat: n.Lat, Lng: n.Lon, LastSeen: last, Stale: time.Since(time.UnixMilli(last)) > staleAfter,
		IATAs: make([]nodeIATA, 0, len(regions)), IsObserver: isObserver, DefaultScope: n.LastScope,
	}
	for _, r := range regions {
		s.IATAs = append(s.IATAs, nodeIATA{r})
	}
	return s
}

func (b *API) neighbors() map[string][]nodeNeighbor {
	out := make(map[string][]nodeNeighbor)
	add := func(to string, n store.DirectLinkNode, l store.DirectLink) {
		code, name := nodeType(n.Role)
		row := nodeNeighbor{
			ID: n.PubKey, PublicKey: n.PubKey, Name: n.Name, NodeType: code, NodeTypeName: name,
			Lat: n.Lat, Lng: n.Lon, LastSeen: parseMs(l.LastSeen), ObservationCount: l.Count,
		}
		if l.SignalCount > 0 {
			row.SNR = &l.AvgSNR
		}
		out[to] = append(out[to], row)
	}
	for _, l := range b.store.DirectLinks(store.NewAnalyticsFilter(neighborHours, nil, nil, false)) {
		add(l.NodeA.PubKey, l.NodeB, l)
		add(l.NodeB.PubKey, l.NodeA, l)
	}
	return out
}

// nodeKey is a node's position in a sorted list. Its encoding is the paging
// cursor, so a page resumes after the last node shown even if others moved.
type nodeKey struct {
	Num int64  `json:"n,omitempty"`
	Str string `json:"s,omitempty"`
	ID  string `json:"id"`
}

func (k nodeKey) compare(o nodeKey) int {
	return cmp.Or(cmp.Compare(k.Num, o.Num), cmp.Compare(k.Str, o.Str))
}

func (k nodeKey) encode() string {
	j, _ := json.Marshal(k)
	return base64.RawURLEncoding.EncodeToString(j)
}

func decodeNodeKey(s string) (k nodeKey, ok bool) {
	j, err := base64.RawURLEncoding.DecodeString(s)
	return k, err == nil && json.Unmarshal(j, &k) == nil && k.ID != ""
}

func (b *API) listNodes(w http.ResponseWriter, r *http.Request) {
	p := params{r.URL.Query()}
	limit := p.limit(50, 2000)
	out := page[nodeSummary]{Items: []nodeSummary{}}
	regions, ok := p.regions()
	if !ok || p.Get("poller") == "true" { // no polling support, so no pollers
		writeJSON(w, out)
		return
	}

	key := map[string]func(nodeSummary) nodeKey{
		"":          func(n nodeSummary) nodeKey { return nodeKey{Num: n.LastSeen, ID: n.ID} },
		"lastSeen":  func(n nodeSummary) nodeKey { return nodeKey{Num: n.LastSeen, ID: n.ID} },
		"name":      func(n nodeSummary) nodeKey { return nodeKey{Str: strings.ToLower(n.Name), ID: n.ID} },
		"type":      func(n nodeSummary) nodeKey { return nodeKey{Str: n.NodeTypeName, ID: n.ID} },
		"neighbors": func(n nodeSummary) nodeKey { return nodeKey{Num: int64(n.KnownNeighborCount), ID: n.ID} },
	}[p.Get("sort")]
	if key == nil {
		badRequest(w, "invalid sort")
		return
	}
	desc := p.Get("order") == "desc" || (p.Get("order") == "" && p.Get("sort") != "name" && p.Get("sort") != "type")
	order := func(a, b nodeKey) int {
		c := a.compare(b)
		if desc {
			c = -c
		}
		return cmp.Or(c, strings.Compare(a.ID, b.ID))
	}

	var typeName string
	if t := cmp.Or(p.Get("typeName"), p.Get("nodeTypeName"), p.Get("type")); t != "" {
		typeName = map[string]string{"1": "companion", "2": "repeater", "3": "room_server", "4": "sensor"}[t]
		if typeName == "" {
			typeName = t
		}
	}
	name, prefix := strings.ToLower(p.Get("name")), strings.ToLower(p.Get("pubkeyPrefix"))
	pubkey, scope := p.Get("pubkey"), p.Get("scope")

	heard, observers, neighbors := b.nodeRegions(), b.store.ObserverNodePubKeys(), b.neighbors()
	rows := make([]nodeSummary, 0)
	for _, n := range b.store.Nodes() {
		if (name != "" && !strings.Contains(strings.ToLower(n.Name), name)) ||
			!strings.HasPrefix(strings.ToLower(n.PubKey), prefix) ||
			(pubkey != "" && !strings.EqualFold(n.PubKey, pubkey)) ||
			(scope != "" && !slices.Contains(n.Scopes, scope)) ||
			(len(regions) > 0 && !slices.ContainsFunc(heard[n.PubKey], func(r string) bool { return slices.Contains(regions, r) })) {
			continue
		}
		row := newNodeSummary(n, heard[n.PubKey], observers[n.PubKey])
		if typeName != "" && row.NodeTypeName != typeName {
			continue
		}
		near := neighbors[n.PubKey]
		row.KnownNeighborCount = len(near)
		if p.Get("neighbors") == "true" {
			for _, o := range near {
				row.NeighborIDs = append(row.NeighborIDs, o.ID)
			}
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b nodeSummary) int { return order(key(a), key(b)) })

	if c := cmp.Or(p.Get("pageCursor"), p.Get("cursor")); c != "" {
		after, ok := decodeNodeKey(c)
		if !ok {
			badRequest(w, "invalid cursor")
			return
		}
		i, _ := slices.BinarySearchFunc(rows, after, func(n nodeSummary, k nodeKey) int {
			if order(key(n), k) <= 0 {
				return -1
			}
			return 1
		})
		rows = rows[i:]
	}
	if len(rows) > limit {
		rows = rows[:limit]
		out.HasMore, out.NextCursor = true, key(rows[limit-1]).encode()
	}
	out.Items = rows
	writeJSON(w, out)
}

func (b *API) findNode(r *http.Request) *store.Node {
	id := mux.Vars(r)["id"]
	if n := b.store.NodeByPubKey(strings.ToLower(id)); n != nil {
		return n
	}
	return b.store.NodeOrObserver(id)
}

func (b *API) getNode(w http.ResponseWriter, r *http.Request) {
	n := b.findNode(r)
	if n == nil {
		notFound(w)
		return
	}
	d := nodeDetail{
		nodeSummary: newNodeSummary(n, b.nodeRegions()[n.PubKey], b.store.IsObserverNode(n.PubKey)),
		FirstSeen:   parseMs(n.FirstSeen),
	}
	if adverts := b.store.NodeAdverts(n.PubKey, 0, 1); len(adverts) > 0 {
		d.LastAdvertAt = adverts[0].Tx.FirstSeenMs
	}
	for _, o := range b.neighbors()[n.PubKey] {
		d.NeighborIDs = append(d.NeighborIDs, o.ID)
	}
	d.KnownNeighborCount = len(d.NeighborIDs)
	writeJSON(w, d)
}

func (b *API) getNodeNeighbors(w http.ResponseWriter, r *http.Request) {
	n := b.findNode(r)
	if n == nil {
		notFound(w)
		return
	}
	out := b.neighbors()[n.PubKey]
	if out == nil {
		out = []nodeNeighbor{}
	}
	writeJSON(w, out)
}

type nodeObservation struct {
	ID              int64    `json:"id"`
	PacketHash      string   `json:"packetHash"`
	PayloadType     int      `json:"payloadType"`
	PayloadTypeName string   `json:"payloadTypeName"`
	HeardAt         int64    `json:"heardAt"`
	IATA            string   `json:"iata"`
	ObserverID      string   `json:"observerId"`
	ObserverName    string   `json:"observerName"`
	HopCount        int      `json:"hopCount"`
	RSSI            *int     `json:"rssi,omitempty"`
	SNR             *float64 `json:"snr,omitempty"`
}

// getNodeObservations lists receptions of the node's own adverts from the
// in-memory window. A page is a run of whole adverts: the cursor is an advert's
// transmission id, so one advert's receptions are never split or repeated.
func (b *API) getNodeObservations(w http.ResponseWriter, r *http.Request) {
	n := b.findNode(r)
	if n == nil {
		notFound(w)
		return
	}
	p := params{r.URL.Query()}
	cursor, ok := p.cursor()
	if !ok {
		badRequest(w, "invalid cursor")
		return
	}
	limit := p.limit(50, 200)
	out := page[nodeObservation]{Items: []nodeObservation{}}
	// Every advert has at least one reception, so limit+1 always suffices.
	adverts := b.store.NodeAdverts(n.PubKey, cursor, limit+1)
	for i, a := range adverts {
		for _, o := range slices.Backward(a.Obs) {
			out.Items = append(out.Items, nodeObservation{
				ID: o.ID, PacketHash: a.Tx.Hash, PayloadType: a.Tx.PayloadType, PayloadTypeName: decoder.PayloadName(a.Tx.PayloadType),
				HeardAt: o.TimestampMs, IATA: o.ObserverIATA, ObserverID: o.ObserverID, ObserverName: observerName(o),
				HopCount: len(o.Path), RSSI: rssi(o), SNR: o.SNRPtr(),
			})
		}
		if len(out.Items) >= limit && i+1 < len(adverts) {
			out.HasMore, out.NextCursor = true, a.Tx.ID
			break
		}
	}
	writeJSON(w, out)
}
