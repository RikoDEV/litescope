package store

import (
	"math"
	"testing"

	"github.com/litescope/backend/internal/db"
)

func TestPacketsUnfilteredPageBounds(t *testing.T) {
	s := New()
	var rows []*db.TxRow
	for i := int64(1); i <= 5; i++ {
		rows = append(rows, &db.TxRow{ID: i, Hash: string(rune('a' + i)), FirstSeen: "2026-01-01T00:00:00Z"})
	}
	s.Load(rows, nil, nil, nil)
	for _, c := range []struct {
		limit, offset int
		want          []int64
	}{
		{2, 0, []int64{5, 4}}, {2, 2, []int64{3, 2}}, {2, 4, []int64{1}}, {2, 5, nil}, {2, 99, nil},
		{0, 0, nil}, {math.MaxInt, 0, []int64{5, 4, 3, 2, 1}}, {2, math.MaxInt, nil}, {-1, -1, nil},
	} {
		page, total := s.Packets(c.limit, c.offset)
		if total != 5 || len(page) != len(c.want) {
			t.Fatalf("Packets(%d, %d) = %d packets of %d, want %d of 5", c.limit, c.offset, len(page), total, len(c.want))
		}
		for i, id := range c.want {
			if page[i].ID != id {
				t.Errorf("Packets(%d, %d)[%d] = %d, want %d", c.limit, c.offset, i, page[i].ID, id)
			}
		}
	}
	if s.packets[0].ID != 1 {
		t.Error("paging reordered the store")
	}
}
