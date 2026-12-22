package store

import (
	"slices"
	"sort"
	"strings"
)

// PacketPageQuery selects a page of packets by id cursor rather than offset, so
// a page boundary stays put while new packets keep arriving.
type PacketPageQuery struct {
	BeforeID     int64 // only packets with a smaller id; 0 = start at the newest
	Limit        int
	PayloadTypes map[int]bool
	RouteTypes   map[int]bool
	Scopes       map[string]bool
	HashPrefix   string // lowercase hex
	SinceMs      int64  // first seen at/after
	UntilMs      int64  // first seen at/before; 0 = no bound
	Regions      []string
}

// PacketSnapshot pairs a packet with the observations it had while the store
// lock was held. Observations are only ever appended, so Obs stays valid (and
// race-free) after the lock is released, unlike reading Tx.Observations.
type PacketSnapshot struct {
	Tx  *Tx
	Obs []*Obs
}

// Snapshot captures t's observations. The caller must hold the store lock, own
// t (BuildTx), or be the goroutine that applies AddTxBatch.
func (t *Tx) Snapshot() PacketSnapshot {
	return PacketSnapshot{Tx: t, Obs: slices.Clip(t.Observations)}
}

// PacketsBefore returns up to q.Limit in-memory packets matching q, newest id
// first, plus the first transmission id held in memory. Both come from one
// locked read, so continuing in the archive at min(BeforeID, windowStart)
// neither skips nor repeats packets when a Prune runs in between.
func (s *Store) PacketsBefore(q PacketPageQuery) (page []PacketSnapshot, windowStart int64) {
	regions := NewAnalyticsFilter(0, q.Regions, nil, false)
	s.mu.RLock()
	defer s.mu.RUnlock()
	windowStart = s.lastTxID + 1
	if len(s.packets) > 0 {
		windowStart = s.packets[0].ID
	}
	end := len(s.packets)
	if q.BeforeID > 0 {
		// packets are appended in id order (see Load / LoadSince)
		end = sort.Search(len(s.packets), func(i int) bool { return s.packets[i].ID >= q.BeforeID })
	}
	start := min(s.scanStart(q.SinceMs), end)
	for _, tx := range slices.Backward(s.packets[start:end]) {
		if len(page) >= q.Limit {
			break
		}
		if q.matches(tx) && regions.regionOK(tx) {
			page = append(page, tx.Snapshot())
		}
	}
	return page, windowStart
}

func (q PacketPageQuery) matches(tx *Tx) bool {
	return (q.SinceMs <= 0 || tx.FirstSeenMs >= q.SinceMs) &&
		(q.UntilMs <= 0 || tx.FirstSeenMs <= q.UntilMs) &&
		(len(q.PayloadTypes) == 0 || q.PayloadTypes[tx.PayloadType]) &&
		(len(q.RouteTypes) == 0 || q.RouteTypes[tx.RouteType]) &&
		(q.HashPrefix == "" || strings.HasPrefix(tx.Hash, q.HashPrefix)) &&
		(len(q.Scopes) == 0 || q.Scopes[tx.BestObservation().BestScope])
}

// PacketSnapshotByHash returns the in-memory packet with this content hash.
func (s *Store) PacketSnapshotByHash(hash string) (PacketSnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tx := s.byHash[hash]
	if tx == nil {
		return PacketSnapshot{}, false
	}
	return tx.Snapshot(), true
}

// NodeAdverts returns up to limit of the node's own adverts with an id below
// beforeID (0 = newest), newest first.
func (s *Store) NodeAdverts(pk string, beforeID int64, limit int) []PacketSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []PacketSnapshot
	for _, tx := range slices.Backward(s.byNode[pk]) {
		if len(out) >= limit {
			break
		}
		if beforeID <= 0 || tx.ID < beforeID {
			out = append(out, tx.Snapshot())
		}
	}
	return out
}

// RegionCenter is the average position of a region's located observers.
type RegionCenter struct{ Lat, Lon float64 }

// RegionCenters maps observer IATA codes to the centre of their located
// observers; regions without a located observer are absent. The returned map is
// shared: callers must not modify it.
func (s *Store) RegionCenters() map[string]RegionCenter {
	return cachedAnalytics(s, "regionCenters", func() map[string]RegionCenter {
		s.mu.RLock()
		defer s.mu.RUnlock()
		ids := make([]string, 0, len(s.observers))
		for id := range s.observers {
			ids = append(ids, id)
		}
		sum := make(map[string]RegionCenter)
		count := make(map[string]float64)
		for id, n := range s.observerNodeIndex(ids, hasUsableLocation) {
			code := normalizeIATA(s.observers[id].IATA)
			if code == "" {
				continue
			}
			c := sum[code]
			sum[code] = RegionCenter{c.Lat + *n.Lat, c.Lon + *n.Lon}
			count[code]++
		}
		for code, c := range sum {
			sum[code] = RegionCenter{c.Lat / count[code], c.Lon / count[code]}
		}
		return sum
	})
}
