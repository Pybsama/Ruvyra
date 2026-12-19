package pipeline

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// tailBuffer keeps the last bytes written (ffmpeg's stderr, for errors).
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// proc is a running ffmpeg.
type proc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	tail   *tailBuffer
	done   chan struct{}
	err    error
	redact func(string) string
}

type procOptions struct {
	Stdout io.Writer // default: discarded
	// DataStdin means stdin carries media (relays); Stop closes it instead
	// of sending "q".
	DataStdin bool
	Redact    func(string) string // applied to error output (stream keys)
	Log       *slog.Logger
	Env       []string
}

// startFFmpeg runs ffmpeg with args (after common flags).
func startFFmpeg(bin string, args []string, o procOptions) (*proc, error) {
	full := append([]string{"-hide_banner", "-loglevel", "warning", "-y"}, args...)
	cmd := exec.Command(bin, full...)
	p := &proc{cmd: cmd, tail: &tailBuffer{max: 4096}, done: make(chan struct{}), redact: o.Redact}
	cmd.Stderr = p.tail
	cmd.Stdout = o.Stdout
	if o.Env != nil {
		cmd.Env = append(os.Environ(), o.Env...)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	p.stdin = in
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// Done is closed when ffmpeg exits.
func (p *proc) Done() <-chan struct{} { return p.done }

// Err is ffmpeg's failure with the end of its log (after Done).
func (p *proc) Err() error {
	if p.err == nil {
		return nil
	}
	msg := p.tail.String()
	if p.redact != nil {
		msg = p.redact(msg)
	}
	if i := strings.LastIndex(msg, "\n"); len(msg) > 600 && i > 0 {
		msg = msg[len(msg)-600:]
	}
	return fmt.Errorf("ffmpeg: %v: %s", p.err, msg)
}

// Stop asks ffmpeg to finish and finalize its outputs (MP4 trailers) with
// one SIGINT ("q" where signals aren't available); a second signal would
// make it abort without trailers. A relay (dataStdin) ends at EOF instead.
// On an RTP input, interrupt while packets still flow: a quiet socket keeps
// ffmpeg waiting for its 10 s read timeout. After 20 s it is killed.
func (p *proc) Stop(dataStdin bool) error {
	select {
	case <-p.done:
		return p.exitErr()
	default:
	}
	if dataStdin {
		_ = p.stdin.Close()
	} else if err := p.cmd.Process.Signal(os.Interrupt); err != nil {
		_, _ = p.stdin.Write([]byte("q"))
		_ = p.stdin.Close()
	}
	select {
	case <-p.done:
		return p.exitErr()
	case <-time.After(20 * time.Second):
	}
	_ = p.cmd.Process.Kill()
	<-p.done
	return errors.Join(errors.New("ffmpeg did not stop in time"), p.Err())
}

// exitErr is Err, except that the exit code 255 ffmpeg uses after an
// interrupt counts as a clean stop.
func (p *proc) exitErr() error {
	if stoppedOK(p.err) {
		return nil
	}
	return p.Err()
}

// stoppedOK reports whether an exit after Stop is a normal one: ffmpeg
// returns 255 when interrupted by "q" on some inputs.
func stoppedOK(err error) bool {
	if err == nil {
		return true
	}
	var ee *exec.ExitError
	return errors.As(err, &ee) && ee.ExitCode() == 255
}
