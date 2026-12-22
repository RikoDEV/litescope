// Package beacon serves the subset of the Beacon server API that the
// MeshCore-Beacon mobile app needs (issue #121), backed by liteScope's store.
//
// It is an adapter: response shapes follow Beacon's published API, nothing here
// is used by the liteScope web UI, and it never writes. Ids are public keys,
// observer ids and transmission ids; the app treats them as opaque.
//
// REST lives under /api/v1. The app opens the same /ws path as the web UI, so
// connections are told apart by the ticket header it sends after /ws-ticket.
package beacon

import (
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/litescope/backend/internal/db"
	"github.com/litescope/backend/internal/store"
	"github.com/litescope/backend/internal/version"
)

// TicketHeader marks a /ws upgrade as coming from a Beacon client.
const TicketHeader = "X-Beacon-Ticket"

// ticketValue only routes the connection; it grants nothing (/ws is public).
const ticketValue = "litescope"

// disabledTabs are the app's tabs this adapter has no data for yet.
const disabledTabs = "channels,observers,routes,traces,atlas,analytics"

type Options struct {
	Store *store.Store
	// Archive reads packets older than the memory window; nil = all in memory.
	Archive *db.DB
	// NodeRegions maps node pubkeys to the regions that heard them.
	NodeRegions func() map[string][]string
	// ObsRawHex loads per-observation raw packets by transmission id.
	ObsRawHex   func(txID int64) (map[int64]string, error)
	ScopeList   []string
	CheckOrigin func(*http.Request) bool
}

type API struct {
	store       *store.Store
	archive     *db.DB
	nodeRegions func() map[string][]string
	obsRawHex   func(int64) (map[int64]string, error)
	scopeList   []string
	resolver    *resolver
	hub         *hub

	// nodes last seen by PublishNodes; used by the refresh goroutine only.
	published map[string]*store.Node
}

func New(o Options) *API {
	b := &API{
		store: o.Store, archive: o.Archive, nodeRegions: o.NodeRegions, obsRawHex: o.ObsRawHex,
		scopeList: o.ScopeList, resolver: &resolver{store: o.Store}, hub: newHub(o.CheckOrigin),
	}
	if b.nodeRegions == nil {
		b.nodeRegions = o.Store.NodeRegionsAll
	}
	return b
}

// Register adds the REST routes to a router mounted at /api/v1.
func (b *API) Register(r *mux.Router) {
	get := func(path string, h http.HandlerFunc) { r.HandleFunc(path, h).Methods("GET", "OPTIONS") }
	get("/info", b.getInfo)
	get("/ws-ticket", b.getTicket)
	get("/iatas", b.listIATAs)
	get("/iatas/{iata}/border", emptyObject)
	get("/regions", emptyList)
	get("/scopes", b.listScopes)
	get("/brokers", emptyList)
	get("/brokers/sources", emptyList)
	get("/packets", b.listPackets)
	get("/packets/{hash}", b.getPacket)
	get("/nodes", b.listNodes)
	get("/nodes/{id}", b.getNode)
	get("/nodes/{id}/neighbors", b.getNodeNeighbors)
	get("/nodes/{id}/observations", b.getNodeObservations)
	r.NotFoundHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { notFound(w) })
}

// ServeWS upgrades a request carrying TicketHeader.
func (b *API) ServeWS(w http.ResponseWriter, r *http.Request) { b.hub.serve(w, r) }

// ServeConfigJS tells the app which tabs to hide.
func (b *API) ServeConfigJS(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/javascript")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write([]byte(`window.__BEACON_CONFIG__ = {"VITE_DISABLED_TABS":"` + disabledTabs + `"};` + "\n")) //nolint:errcheck
}

func (b *API) getInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, map[string]any{
		"serverVersion": "litescope-" + version.Version,
		// Everything optional is off: accounts, alerts, push and polling.
		"features": map[string]any{"accounts": "off", "alerts": false, "polling": false, "telemetryRequests": false, "registration": false},
		"display":  map[string]any{"temperatureUnit": "c", "distanceUnit": "metric"},
	})
}

func (b *API) getTicket(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"ticket": ticketValue, "expiresAt": time.Now().Add(time.Minute).UnixMilli()})
}

type iataRow struct {
	IATA        string   `json:"iata"`
	DisplayName string   `json:"displayName"`
	Lat         *float64 `json:"lat,omitempty"`
	Lon         *float64 `json:"lon,omitempty"`
}

// listIATAs positions each region at the centre of its located observers: the
// backend validates IATA codes but has no airport names or coordinates.
func (b *API) listIATAs(w http.ResponseWriter, _ *http.Request) {
	centers := b.store.RegionCenters()
	out := []iataRow{}
	for _, code := range b.store.IATAs() {
		row := iataRow{IATA: code, DisplayName: code}
		if c, ok := centers[code]; ok {
			row.Lat, row.Lon = &c.Lat, &c.Lon
		}
		out = append(out, row)
	}
	writeJSON(w, out)
}

func (b *API) listScopes(w http.ResponseWriter, _ *http.Request) {
	set := make(map[string]bool)
	for _, s := range b.scopeList {
		if s != "" {
			set["#"+strings.TrimPrefix(s, "#")] = true
		}
	}
	for _, n := range b.store.Nodes() {
		for _, s := range n.Scopes {
			set[s] = true
		}
	}
	out := keys(set)
	slices.Sort(out)
	writeJSON(w, out)
}

// page is Beacon's list envelope. NextCursor is a transmission id or an opaque
// string; the app passes it back unchanged.
type page[T any] struct {
	Items      []T  `json:"items"`
	HasMore    bool `json:"hasMore"`
	NextCursor any  `json:"nextCursor,omitempty"`
}

func emptyList(w http.ResponseWriter, _ *http.Request)   { writeJSON(w, []any{}) }
func emptyObject(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]any{}) }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": message}}) //nolint:errcheck
}

func notFound(w http.ResponseWriter)               { writeError(w, http.StatusNotFound, "not_found", "not found") }
func badRequest(w http.ResponseWriter, msg string) { writeError(w, http.StatusBadRequest, "bad_request", msg) }

func keys[K comparable](m map[K]bool) []K {
	if len(m) == 0 {
		return []K{}
	}
	return slices.Collect(maps.Keys(m))
}

func isHex(s string) bool {
	if len(s)%2 != 0 {
		s += "0"
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// params reads Beacon query parameters.
type params struct{ url.Values }

func (p params) limit(def, most int) int {
	n, err := strconv.Atoi(p.Get("limit"))
	if err != nil || n <= 0 {
		return def
	}
	return min(n, most)
}

func (p params) int64(key string) int64 {
	n, _ := strconv.ParseInt(p.Get(key), 10, 64)
	return max(n, 0)
}

// cursor parses a numeric id cursor; ok is false when it is malformed.
func (p params) cursor() (id int64, ok bool) {
	s := p.Get("cursor")
	if s == "" {
		return 0, true
	}
	id, err := strconv.ParseInt(s, 10, 64)
	return id, err == nil && id > 0
}

// set collects comma-separated values from any of the keys.
func (p params) set(names ...string) map[string]bool {
	out := make(map[string]bool)
	for _, name := range names {
		for _, v := range p.Values[name] {
			for s := range strings.SplitSeq(v, ",") {
				if s = strings.TrimSpace(s); s != "" {
					out[s] = true
				}
			}
		}
	}
	return out
}

func (p params) intSet(names ...string) map[int]bool {
	out := make(map[int]bool)
	for s := range p.set(names...) {
		if n, err := strconv.Atoi(s); err == nil {
			out[n] = true
		}
	}
	return out
}

// regions returns the requested IATA codes. ok is false when the request names
// only region groups, which this server has none of: that must match nothing,
// not everything.
func (p params) regions() (codes []string, ok bool) {
	for code := range p.set("iatas", "iata") {
		codes = append(codes, strings.ToUpper(code))
	}
	slices.Sort(codes)
	return codes, len(codes) > 0 || len(p.set("region", "regionId")) == 0
}
