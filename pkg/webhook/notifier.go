// Package webhook delivers signed lifecycle events to customer backends
// (Architecture §11): one bounded queue and worker per URL, retries with
// exponential backoff, JWT signature carrying the body's SHA-256.
package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/logger"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/utils"
)

// Options tune delivery. Zero values use the Architecture §11 defaults.
type Options struct {
	QueueSize int           // per URL, default 1000
	Retries   int           // retries after the first attempt, default 3
	Backoff   time.Duration // first retry delay, doubled each time, default 1 s
	Timeout   time.Duration // per request, default 5 s
	Client    *http.Client
}

func (o *Options) defaults() {
	if o.QueueSize <= 0 {
		o.QueueSize = 1000
	}
	if o.Retries < 0 {
		o.Retries = 0
	} else if o.Retries == 0 {
		o.Retries = 3
	}
	if o.Backoff <= 0 {
		o.Backoff = time.Second
	}
	if o.Timeout <= 0 {
		o.Timeout = 5 * time.Second
	}
	if o.Client == nil {
		o.Client = &http.Client{}
	}
}

// Notifier sends events to every configured URL.
type Notifier struct {
	apiKey, secret string
	opts           Options
	logger         *slog.Logger
	queues         []*queue
	ctx            context.Context
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	stopOnce       sync.Once
	mu             sync.RWMutex // guards closed vs. sends on queue channels
	closed         bool

	dropped   atomic.Int64
	delivered atomic.Int64
	failed    atomic.Int64
}

type queue struct {
	url string
	ch  chan []byte
}

// New starts a notifier. It returns nil when urls is empty (a nil *Notifier is a no-op).
func New(urls []string, apiKey, secret string, opts Options, log *slog.Logger) *Notifier {
	if len(urls) == 0 {
		return nil
	}
	opts.defaults()
	ctx, cancel := context.WithCancel(context.Background())
	n := &Notifier{apiKey: apiKey, secret: secret, opts: opts, logger: log, ctx: ctx, cancel: cancel}
	for _, u := range urls {
		q := &queue{url: u, ch: make(chan []byte, opts.QueueSize)}
		n.queues = append(n.queues, q)
		n.wg.Add(1)
		go n.worker(q)
	}
	return n
}

// Notify enqueues ev for every URL without blocking. ID and CreatedAt are filled in.
func (n *Notifier) Notify(ev *protocol.WebhookEvent) {
	if n == nil {
		return
	}
	if ev.ID == "" {
		ev.ID = utils.NewGUID(utils.EventPrefix)
	}
	if ev.CreatedAt == 0 {
		ev.CreatedAt = time.Now().Unix()
	}
	body, err := json.Marshal(ev)
	if err != nil {
		n.logger.Error("webhook marshal failed", "event", ev.Event, "error", err)
		return
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	if n.closed {
		return
	}
	for _, q := range n.queues {
		select {
		case q.ch <- body:
		default:
			n.dropped.Add(1)
			telemetry.WebhookEvent("dropped")
			n.logger.Warn("webhook queue full, event dropped", "event", ev.Event, "url", logger.RedactURL(q.url))
		}
	}
}

// Stats returns delivered, failed (after all retries) and dropped counts.
func (n *Notifier) Stats() (delivered, failed, dropped int64) {
	if n == nil {
		return 0, 0, 0
	}
	return n.delivered.Load(), n.failed.Load(), n.dropped.Load()
}

// Stop delivers what is queued until ctx ends, then aborts in-flight retries.
func (n *Notifier) Stop(ctx context.Context) {
	if n == nil {
		return
	}
	n.stopOnce.Do(func() {
		n.mu.Lock()
		n.closed = true
		for _, q := range n.queues {
			close(q.ch)
		}
		n.mu.Unlock()
		done := make(chan struct{})
		go func() { n.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			n.cancel()
			<-done
		}
		n.cancel()
	})
}

func (n *Notifier) worker(q *queue) {
	defer n.wg.Done()
	for body := range q.ch {
		if n.deliver(q.url, body) {
			n.delivered.Add(1)
			telemetry.WebhookEvent("delivered")
		} else {
			n.failed.Add(1)
			telemetry.WebhookEvent("failed")
		}
	}
}

// deliver posts body with retries; it reports success.
func (n *Notifier) deliver(url string, body []byte) bool {
	delay := n.opts.Backoff
	for attempt := 0; ; attempt++ {
		err := n.post(url, body)
		if err == nil {
			return true
		}
		if attempt >= n.opts.Retries || !retryable(err) {
			n.logger.Warn("webhook delivery failed", "url", logger.RedactURL(url), "attempts", attempt+1, "error", err)
			return false
		}
		select {
		case <-n.ctx.Done():
			return false
		case <-time.After(delay):
		}
		delay *= 2
	}
}

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("status %d", int(e)) }

// retryable: network errors, 5xx and 429. Other 4xx mean the receiver rejected the event.
func retryable(err error) bool {
	if s, ok := err.(statusError); ok {
		return s >= 500 || s == http.StatusTooManyRequests
	}
	return true
}

func (n *Notifier) post(url string, body []byte) error {
	sig, err := auth.SignWebhook(n.apiKey, n.secret, body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(n.ctx, n.opts.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return statusError(http.StatusBadRequest) // malformed URL: not retryable
	}
	req.Header.Set("Content-Type", protocol.WebhookContentType)
	req.Header.Set("Authorization", sig)
	res, err := n.opts.Client.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return statusError(res.StatusCode)
	}
	return nil
}
