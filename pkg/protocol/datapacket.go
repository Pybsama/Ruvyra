package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
)

// Data channel labels (Architecture §5.6).
const (
	DataChannelReliable = "_reliable"
	DataChannelLossy    = "_lossy"
)

// DataPacketVersion is the current binary frame version.
const DataPacketVersion = 1

// DataPacketKind classifies a data packet.
type DataPacketKind uint8

const (
	DataKindUser          DataPacketKind = 1
	DataKindChat          DataPacketKind = 2
	DataKindTranscription DataPacketKind = 3
	DataKindRPCRequest    DataPacketKind = 4
	DataKindRPCResponse   DataPacketKind = 5
)

func (k DataPacketKind) valid() bool { return k >= DataKindUser && k <= DataKindRPCResponse }

// DataHeader is the JSON header of a data packet.
type DataHeader struct {
	Topic                 string   `json:"topic,omitempty"`
	DestinationIdentities []string `json:"destination_identities,omitempty"`
	ID                    string   `json:"id,omitempty"`
	ParticipantSID        string   `json:"participant_sid,omitempty"`
	ParticipantIdentity   string   `json:"participant_identity,omitempty"`
	Timestamp             int64    `json:"timestamp,omitempty"`
}

// DataPacket is a decoded data channel frame.
type DataPacket struct {
	Kind    DataPacketKind
	Header  DataHeader
	Payload []byte
}

// Errors from the codec.
var (
	ErrPacketTooShort   = errors.New("protocol: data packet too short")
	ErrPacketVersion    = errors.New("protocol: unsupported data packet version")
	ErrPacketKind       = errors.New("protocol: invalid data packet kind")
	ErrPacketHeaderSize = errors.New("protocol: data packet header length out of range")
)

const dataPrefixLen = 4

// MarshalDataPacket encodes p into the binary frame format.
func MarshalDataPacket(p *DataPacket) ([]byte, error) {
	if !p.Kind.valid() {
		return nil, ErrPacketKind
	}
	hdr, err := json.Marshal(&p.Header)
	if err != nil {
		return nil, fmt.Errorf("protocol: data header: %w", err)
	}
	if len(hdr) > 0xFFFF {
		return nil, ErrPacketHeaderSize
	}
	out := make([]byte, dataPrefixLen+len(hdr)+len(p.Payload))
	out[0] = DataPacketVersion
	out[1] = byte(p.Kind)
	binary.BigEndian.PutUint16(out[2:4], uint16(len(hdr)))
	copy(out[dataPrefixLen:], hdr)
	copy(out[dataPrefixLen+len(hdr):], p.Payload)
	return out, nil
}

// UnmarshalDataPacket decodes a binary frame. Payload aliases data.
func UnmarshalDataPacket(data []byte) (*DataPacket, error) {
	if len(data) < dataPrefixLen {
		return nil, ErrPacketTooShort
	}
	if data[0] != DataPacketVersion {
		return nil, ErrPacketVersion
	}
	kind := DataPacketKind(data[1])
	if !kind.valid() {
		return nil, ErrPacketKind
	}
	hlen := int(binary.BigEndian.Uint16(data[2:4]))
	if dataPrefixLen+hlen > len(data) {
		return nil, ErrPacketHeaderSize
	}
	p := &DataPacket{Kind: kind}
	if hlen > 0 {
		if err := json.Unmarshal(data[dataPrefixLen:dataPrefixLen+hlen], &p.Header); err != nil {
			return nil, fmt.Errorf("protocol: data header: %w", err)
		}
	}
	p.Payload = data[dataPrefixLen+hlen:]
	return p, nil
}
