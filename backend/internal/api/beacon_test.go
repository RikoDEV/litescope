package api

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/litescope/backend/internal/db"
	"github.com/litescope/backend/internal/decoder"
	"github.com/litescope/backend/internal/store"
)

type beaconFixture struct {
	t    *testing.T
	db   *db.DB
	st   *store.Store
	srv  *Server
	http *httptest.Server
}

func beaconKey(i int) string { return fmt.Sprintf("%02x", i) + strings.Repeat("ab", 31) }

// advertHex builds an on-air FLOOD advert from node i that travelled via hops.
func advertHex(i int, ts uint32, hops ...byte) string {
	b := append([]byte{decoder.PayloadADVERT<<2 | decoder.RouteFlood, byte(len(hops))}, hops...)
	pk, _ := hex.DecodeString(beaconKey(i))
	b = append(b, pk...)
	b = binary.LittleEndian.AppendUint32(b, ts)
	b = append(b, make([]byte, 64)...)
	b = append(b, 0x92) // repeater, location, name
	lat, lon := int32(52_000_000+i*10_000), int32(21_000_000)
	b = binary.LittleEndian.AppendUint32(b, uint32(lat))
	b = binary.LittleEndian.AppendUint32(b, uint32(lon))
	return hex.EncodeToString(append(b, fmt.Sprintf("Node %02d", i)...))
}

// item decodes a frame the way the ingestor does.
func beaconItem(t *testing.T, raw, observer, iata, scope string, at time.Time) *db.WriteItem {
	t.Helper()
	dec, err := decoder.DecodePacket(raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := at.UTC().Format(time.RFC3339)
	path, _ := json.Marshal(dec.Path.Hops)
	snr, rssi := 7.5, -91.0
	it := &db.WriteItem{
		Tx: &db.TxRow{RawHex: raw, Hash: decoder.ComputeContentHash(raw), FirstSeen: ts, RouteType: dec.Header.RouteType,
			PayloadType: dec.Header.PayloadType, DecodedJSON: decoder.PayloadJSON(&dec.Payload)},
		Obs: &db.ObsRow{ObserverID: observer, ObserverName: "Obs " + iata, ObserverIATA: iata, PathJSON: string(path),
			FloodScope: scope, Timestamp: ts, RawHex: raw, SNR: &snr, RSSI: &rssi},
		Observer: &db.ObserverUpsert{ID: observer, Name: "Obs " + iata, IATA: iata, Now: ts},
	}
	if dec.Header.PayloadType == decoder.PayloadADVERT {
		it.Node = &db.NodeRow{PubKey: dec.Payload.PubKey, Name: dec.Payload.Name, Role: "repeater", Lat: dec.Payload.Lat, Lon: dec.Payload.Lon, LastSeen: ts, Scope: scope}
	}
	return it
}

// newBeaconFixture stores 12 adverts 40 days old and 8 recent ones, from nodes
// 1..20, behind a server with a 7-day memory window.
func newBeaconFixture(t *testing.T) *beaconFixture {
	t.Helper()
	d, err := db.OpenAndMigrate(filepath.ToSlash(filepath.Join(t.TempDir(), "b.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	var items []*db.WriteItem
	for i := 1; i <= 20; i++ {
		at, iata, scope := time.Now().Add(-40*24*time.Hour), "WAW", ""
		if i > 12 {
			at = time.Now().Add(-time.Hour + time.Duration(i)*time.Second)
		}
		if i%2 == 0 {
			iata, scope = "TLL", "#ee"
		}
		// Observer ids are the uppercase keys of nodes 1 (TLL) and 2 (WAW).
		obs := map[string]string{"TLL": beaconKey(1), "WAW": beaconKey(2)}[iata]
		items = append(items, beaconItem(t, advertHex(i, uint32(i)), strings.ToUpper(obs), iata, scope, at))
	}
	if err := d.WriteBatch(items); err != nil {
		t.Fatal(err)
	}
	window := 7 * 24 * time.Hour
	txs, obss, nodes, observers, _, err := d.LoadWindow(time.Now().UTC().Add(-window).Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	st := store.New()
	st.SetLocationRepairEnabled(false)
	st.Load(txs, obss, nodes, observers)
	maxTx, maxObs, _ := d.MaxIDs()
	st.RaiseWatermarks(maxTx, maxObs)
	srv := NewServer(st, NewHub(nil), nil, []string{"*"})
	srv.Archive = NewArchive(d, window)
	srv.ObsRawHex = d.ObservationRawHex
	srv.EnableBeacon([]string{"pl"})
	ts := httptest.NewServer(srv.Router())
	t.Cleanup(ts.Close)
	return &beaconFixture{t, d, st, srv, ts}
}

func (f *beaconFixture) get(path string, status int) map[string]any {
	f.t.Helper()
	var out map[string]any
	f.getInto(path, status, &out)
	return out
}

func (f *beaconFixture) getInto(path string, status int, out any) {
	f.t.Helper()
	res, err := http.Get(f.http.URL + path)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		f.t.Fatalf("GET %s = %d, want %d", path, res.StatusCode, status)
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		f.t.Fatalf("GET %s: %v", path, err)
	}
}

// walk follows cursors like the app does and returns every item's id field.
func (f *beaconFixture) walk(path, id string) []string {
	f.t.Helper()
	var ids []string
	cursor := ""
	for range 100 {
		p := f.get(path+cursor, 200)
		for _, it := range p["items"].([]any) {
			ids = append(ids, it.(map[string]any)[id].(string))
		}
		if p["hasMore"] != true {
			return ids
		}
		switch c := p["nextCursor"].(type) {
		case float64:
			cursor = fmt.Sprintf("&cursor=%.0f", c)
		case string:
			cursor = "&cursor=" + c
		default:
			f.t.Fatalf("hasMore without a cursor: %v", p)
		}
	}
	f.t.Fatal("paging never ended")
	return nil
}

func assertDistinct(t *testing.T, ids []string, want int) {
	t.Helper()
	seen := make(map[string]bool)
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("%s repeated", id)
		}
		seen[id] = true
	}
	if len(ids) != want {
		t.Fatalf("got %d items, want %d", len(ids), want)
	}
}

func TestBeaconPacketPagingCrossesIntoArchive(t *testing.T) {
	f := newBeaconFixture(t)
	for _, limit := range []int{1, 3, 8, 20, 50} { // 8 = exactly the in-memory window
		assertDistinct(t, f.walk(fmt.Sprintf("/api/v1/packets?limit=%d", limit), "packetHash"), 20)
	}
	assertDistinct(t, f.walk("/api/v1/packets?limit=3&iatas=TLL", "packetHash"), 10)
	assertDistinct(t, f.walk("/api/v1/packets?limit=3&scopes=%23ee", "packetHash"), 10)
	assertDistinct(t, f.walk("/api/v1/packets?limit=3&routeTypes=1,2&payloadTypes=4", "packetHash"), 20)
	assertDistinct(t, f.walk("/api/v1/packets?limit=3&routeTypes=2,3", "packetHash"), 0)
	assertDistinct(t, f.walk(fmt.Sprintf("/api/v1/packets?limit=3&until=%d", time.Now().Add(-24*time.Hour).UnixMilli()), "packetHash"), 12)

	old := decoder.ComputeContentHash(advertHex(1, 1))
	if got := f.walk("/api/v1/packets?limit=3&hashPrefix="+old[:7], "packetHash"); len(got) != 1 || got[0] != old {
		t.Fatalf("hashPrefix = %v, want [%s]", got, old)
	}
	// Region groups don't exist here: asking for one must not return everything.
	assertDistinct(t, f.walk("/api/v1/packets?region=nowhere", "packetHash"), 0)
	f.get("/api/v1/packets?cursor=abc", 400)
	f.get("/api/v1/packets?hashPrefix=zz", 400)
}

func TestBeaconPacketDetail(t *testing.T) {
	f := newBeaconFixture(t)
	for _, i := range []int{1, 20} { // archived, in memory
		raw := advertHex(i, uint32(i))
		p := f.get("/api/v1/packets/"+decoder.ComputeContentHash(raw), 200)
		if p["rawPayload"] != raw[4:] {
			t.Errorf("rawPayload differs")
		}
		if h := p["header"].(map[string]any); h["raw"] != raw[:2] || h["payloadTypeName"] != "ADVERT" {
			t.Errorf("header = %v", h)
		}
		pl := p["parsedPayload"].(map[string]any)
		if pl["publicKey"] != beaconKey(i) || pl["signature"] != strings.Repeat("00", 64) || p["originPubkey"] != beaconKey(i) {
			t.Errorf("parsedPayload = %v", pl)
		}
		if app := pl["appData"].(map[string]any); app["name"] != fmt.Sprintf("Node %02d", i) || app["longitude"] != 21.0 {
			t.Errorf("appData = %v", app)
		}
		obs := p["observations"].([]any)[0].(map[string]any)
		if obs["rssi"] != -91.0 || obs["resolvedSource"].(map[string]any)["confidence"] != "high" {
			t.Errorf("observation = %v", obs)
		}
	}
	if e := f.get("/api/v1/packets/0000", 404)["error"].(map[string]any); e["message"] == "" {
		t.Error("404 without a message")
	}
	f.get("/api/v1/stats/series", 404) // unknown routes answer in JSON too
}

func TestBeaconTrace(t *testing.T) {
	f := newBeaconFixture(t)
	// DIRECT trace, two 1-byte hops asked for, one SNR (-2.5 dB) collected.
	raw := "2601f6" + "01020304" + "05000000" + "00" + "0e0f"
	if err := f.db.WriteBatch([]*db.WriteItem{beaconItem(t, raw, "OBS", "WAW", "", time.Now())}); err != nil {
		t.Fatal(err)
	}
	f.poll()
	p := f.get("/api/v1/packets/"+decoder.ComputeContentHash(raw), 200)
	pl := p["parsedPayload"].(map[string]any)
	if pl["traceTag"] != "01020304" || pl["authCode"] != 5.0 || fmt.Sprint(pl["pathHashes"]) != "[0e 0f]" || fmt.Sprint(pl["snrValues"]) != "[-2.5]" {
		t.Errorf("trace payload = %v", pl)
	}
	obs := p["observations"].([]any)[0].(map[string]any)
	if obs["pathBytes"] != "0e0f" || obs["wirePathBytes"] != "f6" || obs["pathLength"].(map[string]any)["raw"] != "01" {
		t.Errorf("trace observation = %v", obs)
	}
	if route := p["resolvedRoute"].([]any); len(route) != 2 || route[0].(map[string]any)["confidence"] != "high" {
		t.Errorf("resolvedRoute = %v", route)
	}
}

func TestBeaconNodes(t *testing.T) {
	f := newBeaconFixture(t)
	for _, q := range []string{"", "&sort=name", "&sort=name&order=desc", "&sort=type", "&sort=neighbors&order=desc", "&sort=lastSeen&order=asc"} {
		assertDistinct(t, f.walk("/api/v1/nodes?neighbors=true&limit=7"+q, "id"), 20)
	}
	if ids := f.walk("/api/v1/nodes?limit=7&sort=name", "id"); ids[0] != beaconKey(1) || ids[19] != beaconKey(20) {
		t.Errorf("name order = %v", ids)
	}
	assertDistinct(t, f.walk("/api/v1/nodes?limit=7&iatas=TLL", "id"), 10) // regions from the rollup
	assertDistinct(t, f.walk("/api/v1/nodes?name=node+1", "id"), 10)
	assertDistinct(t, f.walk("/api/v1/nodes?type=companion", "id"), 0)
	assertDistinct(t, f.walk("/api/v1/nodes?pubkeyPrefix=0A", "id"), 1)
	f.get("/api/v1/nodes?cursor=abc", 400)

	n := f.get("/api/v1/nodes/"+beaconKey(1), 200)
	if n["nodeTypeName"] != "repeater" || n["isObserver"] != true || n["stale"] != true {
		t.Errorf("node = %v", n)
	}
	// Node 1 (observer TLL) hears the even nodes 14..20 directly.
	var near []map[string]any
	f.getInto("/api/v1/nodes/"+beaconKey(1)+"/neighbors", 200, &near)
	if len(near) != 4 || near[0]["snr"] != 7.5 || n["knownNeighborCount"] != 4.0 {
		t.Errorf("neighbors = %v", near)
	}
	if o := f.get("/api/v1/nodes/"+beaconKey(20)+"/observations?limit=50", 200)["items"].([]any); len(o) != 1 {
		t.Errorf("observations = %v", o)
	}
	f.get("/api/v1/nodes/ffff", 404)
}

func TestBeaconReferenceData(t *testing.T) {
	f := newBeaconFixture(t)
	var iatas []map[string]any
	f.getInto("/api/v1/iatas", 200, &iatas) // must be an array: the app checks it when adding a server
	if len(iatas) != 2 || iatas[0]["iata"] != "TLL" || iatas[0]["lat"] != 52.01 {
		t.Errorf("iatas = %v", iatas)
	}
	var scopes []string
	f.getInto("/api/v1/scopes", 200, &scopes)
	if fmt.Sprint(scopes) != "[#ee #pl]" {
		t.Errorf("scopes = %v", scopes)
	}
	if f.get("/api/v1/info", 200)["features"].(map[string]any)["accounts"] != "off" {
		t.Error("accounts not off")
	}
	f.get("/api/v1/iatas/TLL/border", 200)
	// The web UI's own API is untouched by the /api/v1 prefix.
	if f.get("/api/nodes", 200)["total"] != 20.0 {
		t.Error("/api/nodes changed")
	}
}

func TestBeaconDisabledByDefault(t *testing.T) {
	ts := httptest.NewServer(NewServer(store.New(), NewHub(nil), nil, []string{"*"}).Router())
	defer ts.Close()
	for _, p := range []string{"/api/v1/info", "/api/v1/iatas", "/config.js"} {
		res, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 404 {
			t.Errorf("%s = %d with the API disabled", p, res.StatusCode)
		}
	}
}

// poll applies new rows the way cmd/server's poll loop does.
func (f *beaconFixture) poll() {
	f.t.Helper()
	tx, obs := f.st.LastIDs()
	txs, obss, err := f.db.LoadSince(tx, obs)
	if err != nil {
		f.t.Fatal(err)
	}
	added, updated := f.st.AddTxBatch(txs, obss)
	f.srv.Beacon.PublishPackets(added, obs)
	f.srv.Beacon.PublishPackets(updated, obs)
}

func (f *beaconFixture) dial(header http.Header) *websocket.Conn {
	f.t.Helper()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(f.http.URL, "http")+"/ws", header)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { c.Close() })
	c.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck
	return c
}

func recv(t *testing.T, c *websocket.Conn, typ string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := c.ReadJSON(&m); err != nil {
		t.Fatalf("waiting for %s: %v", typ, err)
	}
	if m["type"] != typ {
		t.Fatalf("got %v, want type %s", m, typ)
	}
	return m
}

func TestBeaconLive(t *testing.T) {
	f := newBeaconFixture(t)
	ticket := f.get("/api/v1/ws-ticket", 200)["ticket"].(string)
	c := f.dial(http.Header{"X-Beacon-Ticket": {ticket}})
	send := func(v any) {
		if err := c.WriteJSON(v); err != nil {
			t.Fatal(err)
		}
	}
	recv(t, c, "hello")
	send(map[string]any{"v": 1, "type": "configure", "resolvePath": true})
	recv(t, c, "configured")
	send(map[string]any{"v": 1, "type": "subscribe", "id": "active", "scope": map[string]any{
		"iatas": []string{"TLL"}, "events": []string{"packetObservation", "nodeUpdate"}}})
	recv(t, c, "subscribed")
	send(map[string]any{"v": 1, "type": "ping"})
	recv(t, c, "pong")

	write := func(it *db.WriteItem) {
		if err := f.db.WriteBatch([]*db.WriteItem{it}); err != nil {
			t.Fatal(err)
		}
		f.poll()
	}
	raw := advertHex(14, 999)
	write(beaconItem(t, raw, "A", "WAW", "", time.Now())) // filtered out by region
	write(beaconItem(t, advertHex(14, 999, 0x10), "B", "TLL", "", time.Now()))
	m := recv(t, c, "event") // the second observer only
	data := m["data"].(map[string]any)
	obs, packet := data["observation"].(map[string]any), data["packet"].(map[string]any)
	if m["event"] != "packetObservation" || data["packetHash"] != decoder.ComputeContentHash(raw) ||
		obs["observerId"] != "B" || obs["pathBytes"] != "10" || packet["observationCount"] != 2.0 || packet["isFirstObservation"] != false {
		t.Errorf("event = %v", m)
	}
	if hop := obs["resolvedPath"].([]any)[0].(map[string]any); hop["confidence"] != "high" {
		t.Errorf("resolvedPath = %v", hop)
	}

	f.srv.Beacon.PublishNodes() // starting point
	renamed := beaconItem(t, advertHex(16, 5), "B", "TLL", "", time.Now())
	renamed.Node.Name = "Renamed"
	write(renamed)
	recv(t, c, "event") // its packet
	rows, err := f.db.LoadNodeUpdates()
	if err != nil {
		t.Fatal(err)
	}
	f.st.UpdateNodes(rows)
	f.srv.Beacon.PublishNodes()
	for { // node 14 changed too (new adverts); order is not defined
		m := recv(t, c, "event")
		if m["event"] != "nodeUpdate" {
			t.Fatalf("got %v, want nodeUpdate", m)
		}
		if m["data"].(map[string]any)["name"] == "Renamed" {
			break
		}
	}

	// Without the ticket header the same path still serves the web UI's stream.
	ui := f.dial(nil)
	time.Sleep(50 * time.Millisecond)
	f.srv.Hub.Broadcast([]byte(`{"type":"packet"}`))
	recv(t, ui, "packet")
}
