package beacon

import (
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/litescope/backend/internal/db"
	"github.com/litescope/backend/internal/decoder"
	"github.com/litescope/backend/internal/store"
)

var routeNames = [4]string{"TRANSPORT_FLOOD", "FLOOD", "DIRECT", "TRANSPORT_DIRECT"}

func routeName(rt int) string {
	if rt < 0 || rt >= len(routeNames) {
		return "UNKNOWN"
	}
	return routeNames[rt]
}

type pathLength struct {
	Raw      string `json:"raw"`
	HashSize int    `json:"hashSize"`
	HopCount int    `json:"hopCount"`
}

type latestObserver struct {
	ID          string     `json:"id"`
	DisplayName string     `json:"displayName"`
	IATA        string     `json:"iata"`
	PathBytes   string     `json:"pathBytes"`
	PathLength  pathLength `json:"pathLength"`
}

type packetSummary struct {
	PacketHash       string          `json:"packetHash"`
	PayloadType      int             `json:"payloadType"`
	PayloadTypeName  string          `json:"payloadTypeName"`
	RouteType        int             `json:"routeType"`
	RouteTypeName    string          `json:"routeTypeName"`
	FirstHeardAt     int64           `json:"firstHeardAt"`
	LastHeardAt      int64           `json:"lastHeardAt"`
	ObservationCount int             `json:"observationCount"`
	Scope            string          `json:"scope,omitempty"`
	Summary          string          `json:"summary,omitempty"`
	LatestObserver   *latestObserver `json:"latestObserver,omitempty"`
}

type packetHeader struct {
	Raw             string `json:"raw"`
	PayloadType     int    `json:"payloadType"`
	PayloadTypeName string `json:"payloadTypeName"`
	PayloadVersion  int    `json:"payloadVersion"`
	RouteType       int    `json:"routeType"`
	RouteTypeName   string `json:"routeTypeName"`
}

type transportCodes struct {
	RegionCode    int `json:"regionCode"`
	SubRegionCode int `json:"subRegionCode"`
}

type observation struct {
	ID                  int64         `json:"id"`
	ObserverID          string        `json:"observerId"`
	ObserverName        string        `json:"observerName"`
	IATA                string        `json:"iata"`
	HeardAt             int64         `json:"heardAt"`
	RSSI                *int          `json:"rssi,omitempty"`
	SNR                 *float64      `json:"snr,omitempty"`
	PathBytes           string        `json:"pathBytes"`
	WirePathBytes       *string       `json:"wirePathBytes,omitempty"` // TRACE only
	PathLength          pathLength    `json:"pathLength"`
	PropagationTimeMs   int64         `json:"propagationTimeMs"`
	ResolvedPath        []resolvedHop `json:"resolvedPath,omitempty"`
	ResolvedSource      *resolvedHop  `json:"resolvedSource,omitempty"`
	ResolvedDestination *resolvedHop  `json:"resolvedDestination,omitempty"`
}

type packetDetail struct {
	PacketHash       string          `json:"packetHash"`
	Header           packetHeader    `json:"header"`
	TransportCodes   *transportCodes `json:"transportCodes,omitempty"`
	RawPayload       string          `json:"rawPayload"`
	ParsedPayload    map[string]any  `json:"parsedPayload,omitempty"`
	OriginPubkey     string          `json:"originPubkey,omitempty"`
	ChannelHash      string          `json:"channelHash,omitempty"`
	Decrypted        bool            `json:"decrypted"`
	Scope            string          `json:"scope,omitempty"`
	FirstHeardAt     int64           `json:"firstHeardAt"`
	LastHeardAt      int64           `json:"lastHeardAt"`
	FirstToLastMs    int64           `json:"firstToLastMs"`
	ObservationCount int             `json:"observationCount"`
	Brokers          []string        `json:"brokers"`
	Observations     []observation   `json:"observations"`
	ResolvedRoute    []resolvedHop   `json:"resolvedRoute,omitempty"` // TRACE only
}

// pathOf describes an observation's hop hashes (for a TRACE these are the
// payload's hops, as in Beacon). raw is rebuilt from the hops; packet detail
// overrides it with the byte that was on air.
func pathOf(o *store.Obs) (string, pathLength) {
	size := 1
	if len(o.Path) > 0 {
		size = max(1, len(o.Path[0])/2)
	}
	return strings.ToLower(strings.Join(o.Path, "")), pathLength{
		Raw:      fmt.Sprintf("%02x", byte((size-1)&0x03)<<6|byte(len(o.Path)&0x3F)),
		HashSize: size, HopCount: len(o.Path),
	}
}

func observerName(o *store.Obs) string {
	if o.ObserverName != "" {
		return o.ObserverName
	}
	return o.ObserverID[:min(8, len(o.ObserverID))]
}

// latest returns the most recently heard observation, preferring those from the
// requested regions.
func latest(obs []*store.Obs, regions []string) *store.Obs {
	var best *store.Obs
	for _, o := range obs {
		if inRegions(o.ObserverIATA, regions) && (best == nil || o.TimestampMs >= best.TimestampMs) {
			best = o
		}
	}
	return best
}

func inRegions(iata string, regions []string) bool {
	return len(regions) == 0 || slices.Contains(regions, iata)
}

func lastHeard(p store.PacketSnapshot) int64 {
	last := p.Tx.FirstSeenMs
	for _, o := range p.Obs {
		last = max(last, o.TimestampMs)
	}
	return last
}

func observationCount(tx *store.Tx) int {
	if n := tx.BestObservation().UniqueObs; n > 0 {
		return n
	}
	return tx.ObsCount
}

func packetSummaryText(tx *store.Tx) string {
	if tx.PayloadType != decoder.PayloadADVERT {
		return ""
	}
	name, _ := tx.Decoded()["name"].(string)
	return name
}

func summarize(p store.PacketSnapshot, regions []string) packetSummary {
	tx := p.Tx
	s := packetSummary{
		PacketHash: tx.Hash, PayloadType: tx.PayloadType, PayloadTypeName: decoder.PayloadName(tx.PayloadType),
		RouteType: tx.RouteType, RouteTypeName: routeName(tx.RouteType),
		FirstHeardAt: tx.FirstSeenMs, LastHeardAt: lastHeard(p), ObservationCount: observationCount(tx),
		Scope: tx.BestObservation().BestScope, Summary: packetSummaryText(tx),
	}
	if o := latest(p.Obs, regions); o != nil {
		bytes, length := pathOf(o)
		s.LatestObserver = &latestObserver{ID: o.ObserverID, DisplayName: observerName(o), IATA: o.ObserverIATA, PathBytes: bytes, PathLength: length}
	}
	return s
}

func newObservation(o *store.Obs, firstSeenMs int64) observation {
	bytes, length := pathOf(o)
	out := observation{
		ID: o.ID, ObserverID: o.ObserverID, ObserverName: observerName(o), IATA: o.ObserverIATA,
		HeardAt: o.TimestampMs, RSSI: rssi(o), SNR: o.SNRPtr(), PathBytes: bytes, PathLength: length,
	}
	if o.TimestampMs > 0 && firstSeenMs > 0 {
		out.PropagationTimeMs = max(0, o.TimestampMs-firstSeenMs)
	}
	return out
}

func rssi(o *store.Obs) *int {
	if !o.HasRSSI {
		return nil
	}
	v := int(o.RSSI)
	return &v
}

func (b *API) listPackets(w http.ResponseWriter, r *http.Request) {
	p := params{r.URL.Query()}
	limit := p.limit(100, 200)
	cursor, ok := p.cursor()
	if !ok {
		badRequest(w, "invalid cursor")
		return
	}
	regions, ok := p.regions()
	if !ok {
		writeJSON(w, page[packetSummary]{Items: []packetSummary{}})
		return
	}
	q := store.PacketPageQuery{
		BeforeID: cursor, Limit: limit + 1,
		PayloadTypes: p.intSet("payloadTypes", "payloadType"), RouteTypes: p.intSet("routeTypes", "routeType"),
		Scopes: p.set("scopes", "scope"), HashPrefix: strings.ToLower(p.Get("hashPrefix")),
		SinceMs: p.int64("since"), UntilMs: p.int64("until"), Regions: regions,
	}
	if q.HashPrefix != "" && !isHex(q.HashPrefix) {
		badRequest(w, "invalid hashPrefix")
		return
	}
	rows, windowStart := b.store.PacketsBefore(q)
	if len(rows) <= limit && b.archive != nil {
		older, err := b.olderPackets(q, windowStart, q.Limit-len(rows))
		if err != nil {
			// Not reported as the end of the list: the app would stop paging.
			log.Printf("beacon: archive packets: %v", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not read older packets")
			return
		}
		rows = append(rows, older...)
	}
	out := page[packetSummary]{HasMore: len(rows) > limit}
	if out.HasMore {
		rows = rows[:limit]
		out.NextCursor = rows[limit-1].Tx.ID
	}
	out.Items = make([]packetSummary, 0, len(rows))
	for _, row := range rows {
		out.Items = append(out.Items, summarize(row, regions))
	}
	writeJSON(w, out)
}

// olderPackets continues a page in SQLite, below the in-memory window.
func (b *API) olderPackets(q store.PacketPageQuery, windowStart int64, limit int) ([]store.PacketSnapshot, error) {
	before := windowStart
	if q.BeforeID > 0 {
		before = min(before, q.BeforeID)
	}
	iso := func(ms int64) string {
		if ms <= 0 {
			return ""
		}
		return time.UnixMilli(ms).UTC().Format(time.RFC3339)
	}
	rows, obs, err := b.archive.OlderPackets(db.ArchiveQuery{
		PayloadTypes: keys(q.PayloadTypes), RouteTypes: keys(q.RouteTypes), Scopes: keys(q.Scopes),
		HashPrefix: q.HashPrefix, SinceISO: iso(q.SinceMs), UntilISO: iso(q.UntilMs), Regions: q.Regions,
	}, before, limit, 0)
	if err != nil {
		return nil, err
	}
	out := make([]store.PacketSnapshot, 0, len(rows))
	for _, row := range rows {
		out = append(out, store.BuildTx(row, obs[row.ID]).Snapshot())
	}
	return out, nil
}

func (b *API) getPacket(w http.ResponseWriter, r *http.Request) {
	hash := strings.ToLower(mux.Vars(r)["hash"])
	p, ok := b.store.PacketSnapshotByHash(hash)
	if !ok && b.archive != nil {
		row, obs, err := b.archive.PacketByHash(hash)
		if err != nil {
			log.Printf("beacon: archive packet %s: %v", hash, err)
			writeError(w, http.StatusInternalServerError, "internal", "could not read the packet")
			return
		}
		if row != nil {
			p, ok = store.BuildTx(row, obs).Snapshot(), true
		}
	}
	if !ok {
		notFound(w)
		return
	}
	var raw map[int64]string
	if b.obsRawHex != nil {
		var err error
		if raw, err = b.obsRawHex(p.Tx.ID); err != nil {
			log.Printf("beacon: packet %s: observation raw hex: %v", hash, err)
		}
	}
	writeJSON(w, b.detail(p, raw))
}

func (b *API) detail(p store.PacketSnapshot, raw map[int64]string) packetDetail {
	tx := p.Tx
	last := lastHeard(p)
	d := packetDetail{
		PacketHash: tx.Hash, Scope: tx.BestObservation().BestScope,
		Header: packetHeader{
			PayloadType: tx.PayloadType, PayloadTypeName: decoder.PayloadName(tx.PayloadType),
			RouteType: tx.RouteType, RouteTypeName: routeName(tx.RouteType),
		},
		FirstHeardAt: tx.FirstSeenMs, LastHeardAt: last, FirstToLastMs: last - tx.FirstSeenMs,
		ObservationCount: observationCount(tx), Brokers: []string{},
		Observations: make([]observation, 0, len(p.Obs)),
	}
	if tx.PayloadType == decoder.PayloadGRPTXT || tx.PayloadType == decoder.PayloadGRPDATA {
		d.ChannelHash = strings.ToLower(tx.ChannelHash)
		d.Decrypted = groupText(tx.Decoded()) != nil
	}
	trace := tx.PayloadType == decoder.PayloadTRACE
	if f, ok := splitFrame(tx.RawHex); ok {
		d.Header.Raw = fmt.Sprintf("%02x", f.header)
		d.Header.PayloadVersion = int(f.header >> 6)
		d.RawPayload = hex.EncodeToString(f.payload)
		d.ParsedPayload = parsePayload(f, tx.Decoded())
		if t := f.transport; t != nil {
			d.TransportCodes = &transportCodes{RegionCode: int(t[0]) | int(t[1])<<8, SubRegionCode: int(t[2]) | int(t[3])<<8}
		}
		d.OriginPubkey, _ = d.ParsedPayload["publicKey"].(string)
		if hashes, ok := d.ParsedPayload["pathHashes"].([]string); ok && trace {
			d.ResolvedRoute = b.resolver.path(hashes)
		}
	}
	source, destination := b.resolver.endpoints(d.ParsedPayload)
	for _, o := range p.Obs {
		out := newObservation(o, tx.FirstSeenMs)
		out.ResolvedPath = b.resolver.path(o.Path)
		out.ResolvedSource, out.ResolvedDestination = source, destination
		// The same packet travels with a different path to each observer.
		if f, ok := splitFrame(raw[o.ID]); ok {
			out.PathLength.Raw = fmt.Sprintf("%02x", f.pathByte)
			if trace {
				wire := hex.EncodeToString(f.path)
				out.WirePathBytes = &wire
			} else {
				out.PathLength.HashSize = int(f.pathByte>>6) + 1
			}
		}
		d.Observations = append(d.Observations, out)
	}
	return d
}
