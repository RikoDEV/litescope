package beacon

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/litescope/backend/internal/store"
)

type resolvedNode struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	PublicKey string   `json:"publicKey"`
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
}

// resolvedHop lists every node a hash could stand for. A hop is a short pubkey
// prefix, so several matches are normal: they are all reported as "ambiguous"
// rather than guessing one.
type resolvedHop struct {
	Confidence string         `json:"confidence"` // high | ambiguous | none
	Nodes      []resolvedNode `json:"nodes"`
	SNR        *float64       `json:"snr,omitempty"`
}

const resolverTTL = 30 * time.Second // the server's node refresh cadence

// resolver finds nodes by pubkey prefix of any length, via binary search over
// sorted keys. Rebuilt from the store at most once per resolverTTL.
type resolver struct {
	store *store.Store

	mu        sync.Mutex
	builtAt   time.Time
	all       []*store.Node // sorted by lowercase pubkey
	repeaters []*store.Node // the subset that relays packets
}

func (r *resolver) lists() (all, repeaters []*store.Node) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.builtAt.IsZero() || time.Since(r.builtAt) > resolverTTL {
		nodes := r.store.Nodes()
		slices.SortFunc(nodes, func(a, b *store.Node) int {
			return strings.Compare(strings.ToLower(a.PubKey), strings.ToLower(b.PubKey))
		})
		r.all, r.repeaters = nodes, nil
		for _, n := range nodes {
			if n.Role == "repeater" {
				r.repeaters = append(r.repeaters, n)
			}
		}
		r.builtAt = time.Now()
	}
	return r.all, r.repeaters
}

func resolvePrefix(nodes []*store.Node, prefix string) resolvedHop {
	hop := resolvedHop{Confidence: "none", Nodes: []resolvedNode{}}
	prefix = strings.ToLower(prefix)
	if prefix == "" {
		return hop
	}
	i, _ := slices.BinarySearchFunc(nodes, prefix, func(n *store.Node, p string) int {
		return strings.Compare(strings.ToLower(n.PubKey), p)
	})
	for ; i < len(nodes) && strings.HasPrefix(strings.ToLower(nodes[i].PubKey), prefix); i++ {
		n := nodes[i]
		hop.Nodes = append(hop.Nodes, resolvedNode{ID: n.PubKey, Name: n.Name, PublicKey: n.PubKey, Latitude: n.Lat, Longitude: n.Lon})
	}
	switch len(hop.Nodes) {
	case 0:
	case 1:
		hop.Confidence = "high"
	default:
		hop.Confidence = "ambiguous"
	}
	return hop
}

func (r *resolver) path(hops []string) []resolvedHop {
	_, repeaters := r.lists()
	out := make([]resolvedHop, 0, len(hops))
	for _, h := range hops {
		out = append(out, resolvePrefix(repeaters, h))
	}
	return out
}

// endpoints resolves a packet's source and destination, nil where the payload
// type carries none.
func (r *resolver) endpoints(payload map[string]any) (source, destination *resolvedHop) {
	all, _ := r.lists()
	find := func(key string) *resolvedHop {
		h, _ := payload[key].(string)
		if h == "" {
			return nil
		}
		hop := resolvePrefix(all, h)
		return &hop
	}
	if source = find("publicKey"); source != nil {
		return source, nil
	}
	return find("sourceHash"), find("destinationHash")
}
