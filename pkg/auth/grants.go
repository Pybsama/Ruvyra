// Package auth implements Ruvyra access tokens (Architecture §7): HS256 JWTs
// signed with an API secret, carrying identity and permission grants.
package auth

import (
	"slices"
	"time"
)

// Track sources that can be restricted with CanPublishSources.
const (
	SourceCamera           = "camera"
	SourceMicrophone       = "microphone"
	SourceScreenShare      = "screen_share"
	SourceScreenShareAudio = "screen_share_audio"
)

// Participant kinds.
const (
	KindStandard = "standard"
	KindAgent    = "agent"
	KindEgress   = "egress"
	KindIngress  = "ingress"
)

// Grants are the permission flags of a token.
//
// CanPublish/CanSubscribe/CanPublishData are pointers so "absent" can default to true.
type Grants struct {
	RoomCreate bool   `json:"room_create,omitempty"`
	RoomList   bool   `json:"room_list,omitempty"`
	RoomRecord bool   `json:"room_record,omitempty"`
	RoomAdmin  bool   `json:"room_admin,omitempty"`
	RoomJoin   bool   `json:"room_join,omitempty"`
	Room       string `json:"room,omitempty"`

	CanPublish           *bool    `json:"can_publish,omitempty"`
	CanSubscribe         *bool    `json:"can_subscribe,omitempty"`
	CanPublishData       *bool    `json:"can_publish_data,omitempty"`
	CanPublishSources    []string `json:"can_publish_sources,omitempty"`
	CanUpdateOwnMetadata bool     `json:"can_update_own_metadata,omitempty"`
	Hidden               bool     `json:"hidden,omitempty"`
	Recorder             bool     `json:"recorder,omitempty"`
	Agent                bool     `json:"agent,omitempty"`
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// GetCanPublish defaults to true when unset.
func (g *Grants) GetCanPublish() bool { return g != nil && boolOr(g.CanPublish, true) }

// GetCanSubscribe defaults to true when unset.
func (g *Grants) GetCanSubscribe() bool { return g != nil && boolOr(g.CanSubscribe, true) }

// GetCanPublishData defaults to true when unset.
func (g *Grants) GetCanPublishData() bool { return g != nil && boolOr(g.CanPublishData, true) }

// CanPublishSource reports whether a source may be published (empty list = all sources).
func (g *Grants) CanPublishSource(source string) bool {
	if !g.GetCanPublish() {
		return false
	}
	if len(g.CanPublishSources) == 0 {
		return true
	}
	return slices.Contains(g.CanPublishSources, source)
}

// SetCanPublish etc. are convenience setters for token builders.
func (g *Grants) SetCanPublish(v bool)     { g.CanPublish = &v }
func (g *Grants) SetCanSubscribe(v bool)   { g.CanSubscribe = &v }
func (g *Grants) SetCanPublishData(v bool) { g.CanPublishData = &v }

// Clone returns a deep copy.
func (g *Grants) Clone() *Grants {
	if g == nil {
		return nil
	}
	c := *g
	c.CanPublishSources = slices.Clone(g.CanPublishSources)
	if g.CanPublish != nil {
		v := *g.CanPublish
		c.CanPublish = &v
	}
	if g.CanSubscribe != nil {
		v := *g.CanSubscribe
		c.CanSubscribe = &v
	}
	if g.CanPublishData != nil {
		v := *g.CanPublishData
		c.CanPublishData = &v
	}
	return &c
}

// RoomAgentDispatch requests an agent when the room starts.
type RoomAgentDispatch struct {
	AgentName string `json:"agent_name"`
	Metadata  string `json:"metadata,omitempty"`
}

// RoomConfiguration is applied when a token's holder creates the room.
type RoomConfiguration struct {
	Agents           []RoomAgentDispatch `json:"agents,omitempty"`
	EmptyTimeout     uint32              `json:"empty_timeout,omitempty"`
	DepartureTimeout uint32              `json:"departure_timeout,omitempty"`
	MaxParticipants  uint32              `json:"max_participants,omitempty"`
}

// ClaimGrants is everything a verified token tells us.
type ClaimGrants struct {
	Identity   string             `json:"-"`
	Expiry     time.Time          `json:"-"`
	Name       string             `json:"name,omitempty"`
	Metadata   string             `json:"metadata,omitempty"`
	Attributes map[string]string  `json:"attributes,omitempty"`
	Kind       string             `json:"kind,omitempty"`
	Grants     *Grants            `json:"grants,omitempty"`
	RoomConfig *RoomConfiguration `json:"room_config,omitempty"`
	Sha256     string             `json:"sha256,omitempty"`
}

// GetKind returns Kind, defaulting to standard.
func (c *ClaimGrants) GetKind() string {
	if c.Kind == "" {
		return KindStandard
	}
	return c.Kind
}

// CanAdminRoom reports whether the claims allow admin actions on room.
func (c *ClaimGrants) CanAdminRoom(room string) bool {
	return c.Grants != nil && c.Grants.RoomAdmin && c.Grants.Room != "" && c.Grants.Room == room
}

// CanJoinRoom reports whether the claims allow joining room.
func (c *ClaimGrants) CanJoinRoom(room string) bool {
	return c.Grants != nil && c.Grants.RoomJoin && c.Grants.Room != "" && c.Grants.Room == room
}
