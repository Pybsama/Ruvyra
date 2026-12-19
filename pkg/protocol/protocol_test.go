package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// isZero reports whether a decoded JSON value is a zero value (omitempty may drop it).
func isZero(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case float64:
		return x == 0
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// subset checks that every non-zero value in want appears identically in got.
func subset(t *testing.T, path string, want, got any) {
	t.Helper()
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			if isZero(w) && got == nil {
				return
			}
			t.Errorf("%s: want object, got %T", path, got)
			return
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok {
				if !isZero(wv) {
					t.Errorf("%s.%s: missing in re-encoded output (unknown/misspelled field?)", path, k)
				}
				continue
			}
			subset(t, path+"."+k, wv, gv)
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			if isZero(w) && (got == nil || ok) {
				return
			}
			t.Errorf("%s: array mismatch: want %v got %v", path, w, got)
			return
		}
		for i := range w {
			subset(t, path, w[i], g[i])
		}
	default:
		if !reflect.DeepEqual(want, got) {
			t.Errorf("%s: want %v got %v", path, want, got)
		}
	}
}

func runFixtures(t *testing.T, dir string, dec func([]byte) (MessageType, any, error)) {
	files, err := filepath.Glob(filepath.Join("testdata", dir, "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures in %s: %v", dir, err)
	}
	for _, f := range files {
		t.Run(dir+"/"+filepath.Base(f), func(t *testing.T) {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			mt, payload, err := dec(data)
			if err != nil {
				t.Fatal(err)
			}
			out, err := Encode(mt, payload)
			if err != nil {
				t.Fatal(err)
			}
			var want, got any
			_ = json.Unmarshal(data, &want)
			_ = json.Unmarshal(out, &got)
			subset(t, "$", want, got)
		})
	}
}

func TestFixtures(t *testing.T) {
	runFixtures(t, "client", DecodeClientMessage)
	runFixtures(t, "server", DecodeServerMessage)
	runFixtures(t, "worker", DecodeWorkerMessage)
	runFixtures(t, "toworker", DecodeServerWorkerMessage)
}

func TestDecodeErrors(t *testing.T) {
	if _, _, err := DecodeClientMessage([]byte(`{"type":"join","payload":{}}`)); !errors.Is(err, ErrUnknownType) {
		t.Fatalf("server-only type accepted from client: %v", err)
	}
	if _, _, err := DecodeClientMessage([]byte(`not json`)); err == nil {
		t.Fatal("expected envelope error")
	}
	if _, _, err := DecodeClientMessage([]byte(`{"type":"mute","payload":{"sid":5}}`)); err == nil {
		t.Fatal("expected payload type error")
	}
	// Unknown fields are ignored (forward compatibility).
	mt, v, err := DecodeClientMessage([]byte(`{"type":"mute","payload":{"sid":"TR_x","muted":true,"future":1}}`))
	if err != nil || mt != ClientMute || !v.(*MuteRequest).Muted {
		t.Fatalf("forward compat failed: %v", err)
	}
	// Missing payload is allowed.
	if _, v, err := DecodeClientMessage([]byte(`{"type":"leave"}`)); err != nil || v == nil {
		t.Fatalf("missing payload: %v", err)
	}
}

func TestDataPacketRoundTrip(t *testing.T) {
	p := &DataPacket{
		Kind:    DataKindChat,
		Header:  DataHeader{Topic: "chat", DestinationIdentities: []string{"bob"}, ParticipantIdentity: "alice"},
		Payload: []byte{0, 1, 2, 0xff},
	}
	b, err := MarshalDataPacket(p)
	if err != nil {
		t.Fatal(err)
	}
	if b[0] != DataPacketVersion || DataPacketKind(b[1]) != DataKindChat {
		t.Fatal("bad prefix")
	}
	q, err := UnmarshalDataPacket(b)
	if err != nil {
		t.Fatal(err)
	}
	if q.Kind != p.Kind || !bytes.Equal(q.Payload, p.Payload) || !reflect.DeepEqual(q.Header, p.Header) {
		t.Fatalf("round trip mismatch: %+v", q)
	}
	// Empty header + empty payload.
	b, _ = MarshalDataPacket(&DataPacket{Kind: DataKindUser})
	if q, err := UnmarshalDataPacket(b); err != nil || len(q.Payload) != 0 {
		t.Fatalf("empty packet: %v", err)
	}
}

func TestDataPacketMalformed(t *testing.T) {
	cases := map[string]struct {
		in   []byte
		want error
	}{
		"short":       {[]byte{1, 1}, ErrPacketTooShort},
		"version":     {[]byte{2, 1, 0, 0}, ErrPacketVersion},
		"kind zero":   {[]byte{1, 0, 0, 0}, ErrPacketKind},
		"kind big":    {[]byte{1, 99, 0, 0}, ErrPacketKind},
		"header long": {[]byte{1, 1, 0, 10, '{', '}'}, ErrPacketHeaderSize},
	}
	for name, tc := range cases {
		if _, err := UnmarshalDataPacket(tc.in); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v want %v", name, err, tc.want)
		}
	}
	if _, err := UnmarshalDataPacket([]byte{1, 1, 0, 2, '{', 'x'}); err == nil {
		t.Error("bad header json accepted")
	}
	if _, err := MarshalDataPacket(&DataPacket{Kind: 0}); !errors.Is(err, ErrPacketKind) {
		t.Error("invalid kind marshalled")
	}
}

// FuzzUnmarshalDataPacket checks the codec never panics and that anything it
// accepts re-encodes to a frame that decodes to the same packet (the server
// re-marshals every relayed packet after overwriting the sender fields).
func FuzzUnmarshalDataPacket(f *testing.F) {
	b, _ := MarshalDataPacket(&DataPacket{Kind: DataKindUser, Header: DataHeader{Topic: "x"}, Payload: []byte("hi")})
	f.Add(b)
	f.Add([]byte{1, 1, 0, 0})
	f.Add([]byte{1, 5, 0, 2, '{', '}', 0xff})
	f.Add([]byte{1, 2, 0, 4, 'n', 'u', 'l', 'l'})
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := UnmarshalDataPacket(data)
		if err != nil {
			return
		}
		if !bytes.Equal(p.Payload, data[len(data)-len(p.Payload):]) {
			t.Fatal("payload is not the frame tail")
		}
		out, err := MarshalDataPacket(p)
		if err != nil {
			t.Fatalf("accepted packet does not re-encode: %v", err)
		}
		q, err := UnmarshalDataPacket(out)
		if err != nil {
			t.Fatalf("re-encoded packet rejected: %v", err)
		}
		if q.Kind != p.Kind || !bytes.Equal(q.Payload, p.Payload) || !reflect.DeepEqual(q.Header, p.Header) {
			t.Fatalf("round trip changed the packet: %+v -> %+v", p, q)
		}
	})
}

// addFixtures seeds a fuzz target with the shared fixtures of one direction.
func addFixtures(f *testing.F, dir string) {
	files, _ := filepath.Glob(filepath.Join("testdata", dir, "*.json"))
	for _, name := range files {
		if b, err := os.ReadFile(name); err == nil {
			f.Add(b)
		}
	}
}

// fuzzDecode checks a decoder never panics, returns a typed payload exactly
// when it reports no error, and that the payload re-encodes.
func fuzzDecode(t *testing.T, data []byte, decode func([]byte) (MessageType, any, error)) {
	mt, v, err := decode(data)
	if err != nil {
		if v != nil {
			t.Fatalf("payload returned with error %v", err)
		}
		return
	}
	if v == nil {
		t.Fatalf("%s: nil payload without error", mt)
	}
	if _, err := Encode(mt, v); err != nil {
		t.Fatalf("%s: decoded payload does not re-encode: %v", mt, err)
	}
}

func FuzzDecodeClientMessage(f *testing.F) {
	addFixtures(f, "client")
	f.Add([]byte(`{"type":"offer","payload":{"type":"offer","sdp":"v=0"}}`))
	f.Add([]byte(`{"type":"ping","payload":null}`))
	f.Fuzz(func(t *testing.T, data []byte) { fuzzDecode(t, data, DecodeClientMessage) })
}

func FuzzDecodeServerMessage(f *testing.F) {
	addFixtures(f, "server")
	f.Fuzz(func(t *testing.T, data []byte) { fuzzDecode(t, data, DecodeServerMessage) })
}

func FuzzDecodeWorkerMessage(f *testing.F) {
	addFixtures(f, "worker")
	f.Fuzz(func(t *testing.T, data []byte) { fuzzDecode(t, data, DecodeWorkerMessage) })
}

func FuzzDecodeServerWorkerMessage(f *testing.F) {
	addFixtures(f, "toworker")
	f.Fuzz(func(t *testing.T, data []byte) { fuzzDecode(t, data, DecodeServerWorkerMessage) })
}

func TestQualityLayerMapping(t *testing.T) {
	for _, q := range []VideoQuality{QualityLow, QualityMedium, QualityHigh, QualityOff} {
		if LayerToQuality(QualityToLayer(q)) != q {
			t.Errorf("mapping broken for %s", q)
		}
	}
}
