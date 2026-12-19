// Package utils contains small shared helpers.
package utils

import (
	"crypto/rand"
	"math/big"
)

// ID prefixes (Architecture §5.2).
const (
	RoomPrefix          = "RM_"
	ParticipantPrefix   = "PA_"
	TrackPrefix         = "TR_"
	EgressPrefix        = "EG_"
	AgentJobPrefix      = "AJ_"
	AgentWorkerPrefix   = "AW_"
	AgentDispatchPrefix = "AD_"
	NodePrefix          = "ND_"
	EventPrefix         = "EV_"
)

const (
	base62Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	guidLength     = 12
)

var base62Len = big.NewInt(int64(len(base62Alphabet)))

// NewGUID returns prefix followed by 12 random base62 characters from crypto/rand.
func NewGUID(prefix string) string {
	return prefix + RandomString(guidLength)
}

// RandomString returns n random base62 characters from crypto/rand.
func RandomString(n int) string {
	b := make([]byte, n)
	for i := range b {
		idx, err := rand.Int(rand.Reader, base62Len)
		if err != nil {
			// crypto/rand never fails on supported platforms; fail loudly if it does.
			panic("utils: crypto/rand failure: " + err.Error())
		}
		b[i] = base62Alphabet[idx.Int64()]
	}
	return string(b)
}
