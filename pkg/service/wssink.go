package service

import (
	"context"
	"errors"
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

const (
	sinkQueueSize = 512
	writeTimeout  = 5 * time.Second
)

var errSinkClosed = errors.New("service: signal connection closed")

// wsSink is a SignalSink backed by a WebSocket with a single writer goroutine,
// so message order is preserved and Send never blocks.
type wsSink struct {
	conn   *websocket.Conn
	ch     chan []byte
	done   chan struct{}
	once   sync.Once
	logger *slog.Logger
}

func newWSSink(conn *websocket.Conn, logger *slog.Logger) *wsSink {
	s := &wsSink{conn: conn, ch: make(chan []byte, sinkQueueSize), done: make(chan struct{}), logger: logger}
	go s.writeLoop()
	return s
}

func (s *wsSink) Send(t protocol.MessageType, payload any) error {
	b, err := protocol.Encode(t, payload)
	if err != nil {
		return err
	}
	select {
	case <-s.done:
		return errSinkClosed
	default:
	}
	select {
	case s.ch <- b:
		telemetry.SignalMessage(string(t), telemetry.Out)
		return nil
	case <-s.done:
		return errSinkClosed
	default:
		// Slow consumer: drop the connection rather than block media goroutines.
		s.logger.Warn("signal queue full; closing connection")
		s.Close()
		return errSinkClosed
	}
}

func (s *wsSink) writeLoop() {
	for {
		select {
		case <-s.done:
			// Drain what's queued (e.g. a final leave) before closing.
			for {
				select {
				case b := <-s.ch:
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					_ = s.conn.Write(ctx, websocket.MessageText, b)
					cancel()
				default:
					_ = s.conn.Close(websocket.StatusNormalClosure, "")
					return
				}
			}
		case b := <-s.ch:
			ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
			err := s.conn.Write(ctx, websocket.MessageText, b)
			cancel()
			if err != nil {
				s.Close()
			}
		}
	}
}

func (s *wsSink) Close() { s.once.Do(func() { close(s.done) }) }

func (s *wsSink) Done() <-chan struct{} { return s.done }
