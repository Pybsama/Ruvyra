package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"
)

// RealtimeConfig is the OpenAI side of the bridge. Endpoint paths follow the
// Realtime WebRTC guide: POST {BaseURL}/realtime/client_secrets mints an
// ephemeral key carrying the session config, then the SDP offer goes to
// POST {BaseURL}/realtime/calls with that key.
type RealtimeConfig struct {
	BaseURL      string // default https://api.openai.com/v1
	APIKey       string // never logged
	Model        string // default gpt-realtime-2.1
	Voice        string // default alloy
	Instructions string
	// TranscriptionModel transcribes the user's speech (input transcripts).
	TranscriptionModel string // default gpt-4o-mini-transcribe
	HTTP               *http.Client
}

func (c *RealtimeConfig) defaults() {
	if c.BaseURL == "" {
		c.BaseURL = "https://api.openai.com/v1"
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.Model == "" {
		c.Model = "gpt-realtime-2.1"
	}
	if c.Voice == "" {
		c.Voice = "alloy"
	}
	if c.TranscriptionModel == "" {
		c.TranscriptionModel = "gpt-4o-mini-transcribe"
	}
	if c.Instructions == "" {
		c.Instructions = "You are a helpful voice assistant in a video call. Keep answers short and conversational."
	}
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 20 * time.Second}
	}
}

// sessionConfig is the Realtime session: audio in and out, server VAD for
// turn detection (and interruption), transcripts of the user's speech.
func (c *RealtimeConfig) sessionConfig() map[string]any {
	return map[string]any{
		"type":         "realtime",
		"model":        c.Model,
		"instructions": c.Instructions,
		"audio": map[string]any{
			"input": map[string]any{
				"transcription":  map[string]any{"model": c.TranscriptionModel},
				"turn_detection": map[string]any{"type": "server_vad"},
			},
			"output": map[string]any{"voice": c.Voice},
		},
	}
}

// clientSecret mints the ephemeral key for one call.
func (c *RealtimeConfig) clientSecret(ctx context.Context) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"expires_after": map[string]any{"anchor": "created_at", "seconds": 600},
		"session":       c.sessionConfig(),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/realtime/client_secrets", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return "", httpError("client secret", res)
	}
	var out struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || out.Value == "" {
		return "", fmt.Errorf("client secret: bad response (%v)", err)
	}
	return out.Value, nil
}

// httpError reports a non-2xx answer with a short body excerpt (OpenAI error
// messages never echo the key).
func httpError(what string, res *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	return fmt.Errorf("%s: HTTP %d: %s", what, res.StatusCode, strings.TrimSpace(string(b)))
}

// realtimeCall is a live WebRTC connection to the model.
type realtimeCall struct {
	pc *webrtc.PeerConnection
	// ToModel carries the user's Opus RTP to the model.
	ToModel *webrtc.TrackLocalStaticRTP
	events  *webrtc.DataChannel
}

// newOpusAPI is a Pion API with Opus only: both sides speak Opus, so RTP is
// copied as is.
func newOpusAPI() (*webrtc.API, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1"},
		PayloadType:        111,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		return nil, err
	}
	return webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir)), nil
}

// dialRealtime connects to the model. onAudio receives the model's audio
// track; onEvent every oai-events message.
func dialRealtime(ctx context.Context, cfg *RealtimeConfig, onAudio func(*webrtc.TrackRemote), onEvent func(typ string, raw []byte)) (*realtimeCall, error) {
	key, err := cfg.clientSecret(ctx)
	if err != nil {
		return nil, err
	}
	api, err := newOpusAPI()
	if err != nil {
		return nil, err
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	call := &realtimeCall{pc: pc}
	ok := false
	defer func() {
		if !ok {
			_ = pc.Close()
		}
	}()
	call.ToModel, err = webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "user", "ruvyra")
	if err != nil {
		return nil, err
	}
	sender, err := pc.AddTrack(call.ToModel) // sendrecv: the model answers on the same m-line
	if err != nil {
		return nil, err
	}
	go drainRTCP(sender)
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { onAudio(t) })
	if call.events, err = pc.CreateDataChannel("oai-events", nil); err != nil {
		return nil, err
	}
	call.events.OnMessage(func(m webrtc.DataChannelMessage) {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(m.Data, &head) == nil {
			onEvent(head.Type, m.Data)
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return nil, err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return nil, err
	}
	select { // the calls endpoint takes one complete offer (no trickle)
	case <-gathered:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BaseURL+"/realtime/calls", strings.NewReader(pc.LocalDescription().SDP))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/sdp")
	res, err := cfg.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return nil, httpError("realtime call", res)
	}
	answer, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(answer)}); err != nil {
		return nil, fmt.Errorf("realtime call: bad answer: %w", err)
	}
	ok = true
	return call, nil
}

// Send writes a client event on oai-events.
func (c *realtimeCall) Send(ev any) error {
	if c.events.ReadyState() != webrtc.DataChannelStateOpen {
		return errors.New("oai-events not open")
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return c.events.SendText(string(b))
}

func (c *realtimeCall) Close() error { return c.pc.Close() }

func drainRTCP(s *webrtc.RTPSender) {
	buf := make([]byte, 1500)
	for {
		if _, _, err := s.Read(buf); err != nil {
			return
		}
	}
}
