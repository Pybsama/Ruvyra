package routing

import (
	"cmp"
	"slices"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/config"
)

// Selector picks the node for a new room (Architecture §4).
type Selector struct {
	SysloadLimit float64 // nodes at or above this are skipped while others exist
	SortBy       string  // sysload (default) | rooms | clients
	Region       string  // preferred region, "" for none
}

// NewSelector builds a Selector from configuration.
func NewSelector(c config.NodeSelector, region string) Selector {
	return Selector{SysloadLimit: c.SysloadLimit, SortBy: c.SortBy, Region: region}
}

// Select returns the best available node. When every available node is over
// the sysload limit the least loaded one is still returned: refusing rooms
// outright is worse than running hot.
func (s Selector) Select(nodes []*NodeInfo, now time.Time) (*NodeInfo, error) {
	var avail, under []*NodeInfo
	for _, n := range nodes {
		if !n.Available(now) {
			continue
		}
		avail = append(avail, n)
		if s.SysloadLimit <= 0 || n.Stats.Sysload < s.SysloadLimit {
			under = append(under, n)
		}
	}
	if len(avail) == 0 {
		return nil, ErrNoAvailableNodes
	}
	if len(under) > 0 {
		avail = under
	}
	slices.SortFunc(avail, s.compare)
	return avail[0], nil
}

func (s Selector) compare(a, b *NodeInfo) int {
	if s.Region != "" {
		if c := cmp.Compare(regionRank(a, s.Region), regionRank(b, s.Region)); c != 0 {
			return c
		}
	}
	var c int
	switch s.SortBy {
	case "rooms":
		c = cmp.Or(cmp.Compare(a.Stats.NumRooms, b.Stats.NumRooms), cmp.Compare(a.Stats.Sysload, b.Stats.Sysload))
	case "clients":
		c = cmp.Or(cmp.Compare(a.Stats.NumClients, b.Stats.NumClients), cmp.Compare(a.Stats.Sysload, b.Stats.Sysload))
	default:
		c = cmp.Or(cmp.Compare(a.Stats.Sysload, b.Stats.Sysload), cmp.Compare(a.Stats.NumRooms, b.Stats.NumRooms))
	}
	return cmp.Or(c, cmp.Compare(a.ID, b.ID))
}

func regionRank(n *NodeInfo, region string) int {
	if n.Region == region {
		return 0
	}
	return 1
}
