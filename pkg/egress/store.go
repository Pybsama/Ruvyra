package egress

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// Retention keeps ended egress records listable for a day.
const Retention = 24 * time.Hour

// redisKey is the cluster-wide egress hash (Architecture §8): field egress
// id, value a Record as JSON.
const redisKey = "ruvyra:egress"

// Record is a stored egress: its info (secrets removed) and the node whose
// worker runs it.
type Record struct {
	Info   *protocol.EgressInfo `json:"info"`
	NodeID string               `json:"node_id"`
}

// Store keeps egress records. Get returns nil, nil for an unknown id.
type Store interface {
	Put(ctx context.Context, rec Record) error
	Get(ctx context.Context, id string) (*Record, error)
	List(ctx context.Context) ([]Record, error)
}

// IsActive reports whether an egress hasn't ended.
func IsActive(s protocol.EgressStatus) bool {
	return s == protocol.EgressStarting || s == protocol.EgressActive || s == protocol.EgressEnding
}

func expired(info *protocol.EgressInfo, now time.Time) bool {
	return !IsActive(info.Status) && info.EndedAt > 0 && now.Sub(time.UnixMilli(info.EndedAt)) > Retention
}

// cloneInfo deep-copies an EgressInfo.
func cloneInfo(info *protocol.EgressInfo) *protocol.EgressInfo {
	b, _ := json.Marshal(info)
	out := &protocol.EgressInfo{}
	_ = json.Unmarshal(b, out)
	return out
}

// MemoryStore is the single-node store.
type MemoryStore struct {
	mu   sync.Mutex
	recs map[string]Record
	now  func() time.Time
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{recs: map[string]Record{}, now: time.Now}
}

// Put stores a copy of rec and drops records past retention.
func (s *MemoryStore) Put(_ context.Context, rec Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for id, r := range s.recs {
		if expired(r.Info, now) {
			delete(s.recs, id)
		}
	}
	s.recs[rec.Info.EgressID] = Record{Info: cloneInfo(rec.Info), NodeID: rec.NodeID}
	return nil
}

// Get returns a copy of a record.
func (s *MemoryStore) Get(_ context.Context, id string) (*Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.recs[id]
	if !ok {
		return nil, nil
	}
	return &Record{Info: cloneInfo(r.Info), NodeID: r.NodeID}, nil
}

// List returns copies of all records.
func (s *MemoryStore) List(context.Context) ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Record, 0, len(s.recs))
	for _, r := range s.recs {
		out = append(out, Record{Info: cloneInfo(r.Info), NodeID: r.NodeID})
	}
	return out, nil
}

// RedisStore shares records across the cluster, so ListEgress sees every
// node's egresses and Stop/UpdateStream can be forwarded to the right node.
type RedisStore struct {
	rc  *redis.Client
	now func() time.Time
}

// NewRedisStore uses an existing client.
func NewRedisStore(rc *redis.Client) *RedisStore { return &RedisStore{rc: rc, now: time.Now} }

// Put writes a record.
func (s *RedisStore) Put(ctx context.Context, rec Record) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.rc.HSet(ctx, redisKey, rec.Info.EgressID, b).Err()
}

// Get reads a record.
func (s *RedisStore) Get(ctx context.Context, id string) (*Record, error) {
	b, err := s.rc.HGet(ctx, redisKey, id).Bytes()
	if err == redis.Nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec Record
	if err := json.Unmarshal(b, &rec); err != nil || rec.Info == nil {
		return nil, fmt.Errorf("bad egress record %s", id)
	}
	return &rec, nil
}

// List reads every record and deletes those past retention.
func (s *RedisStore) List(ctx context.Context) ([]Record, error) {
	all, err := s.rc.HGetAll(ctx, redisKey).Result()
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]Record, 0, len(all))
	var stale []string
	for id, v := range all {
		var rec Record
		if json.Unmarshal([]byte(v), &rec) != nil || rec.Info == nil {
			stale = append(stale, id)
			continue
		}
		if expired(rec.Info, now) {
			stale = append(stale, id)
			continue
		}
		out = append(out, rec)
	}
	if len(stale) > 0 {
		_ = s.rc.HDel(ctx, redisKey, stale...).Err()
	}
	return out, nil
}
