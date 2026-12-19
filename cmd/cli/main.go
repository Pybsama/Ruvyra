// Command ruvyra is the Ruvyra command-line tool: access tokens, room and
// participant management, egress control and load testing (Task 5.2).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/loadtest"
	"github.com/sonambharti/Ruvyra/sdks/go/ruvyra"
)

const usage = `Usage: ruvyra <command> [subcommand] [flags]

Commands:
  token create         create an access token
  room list            list open rooms
  room create <name>   create a room
  room delete <name>   close a room and disconnect everyone
  participant list     list a room's participants          (-room)
  participant remove   remove a participant                 (-room -identity)
  participant mute     mute or unmute a published track     (-room -identity -track)
  egress start         start a recording or live stream     (-room)
  egress list          list egresses
  egress stop <id>     stop an egress
  dispatch create      send an agent into a room             (-room -agent)
  dispatch list        list a room's agent dispatches        (-room)
  dispatch delete <id> remove a dispatch (the agent leaves)  (-room)
  load-test            simulate concurrent calls and report quality

Connection flags (every command except token create needs a server):
  -url         server URL       (env RUVYRA_URL, default http://localhost:7880)
  -api-key     API key          (env RUVYRA_API_KEY, default devkey)
  -api-secret  API secret       (env RUVYRA_API_SECRET, default secret)

Run "ruvyra <command> [subcommand] -h" for the command's flags.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run executes one command; it returns the process exit code
// (0 ok, 1 failed, 2 usage error).
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	sub := ""
	if cmd != "load-test" && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
		sub, rest = rest[0], rest[1:]
	}
	c := &cli{ctx: ctx, out: stdout, errw: stderr}
	var fn func([]string) error
	switch cmd + " " + sub {
	case "token create":
		fn = c.tokenCreate
	case "room list":
		fn = c.roomList
	case "room create":
		fn = c.roomCreate
	case "room delete":
		fn = c.roomDelete
	case "participant list":
		fn = c.participantList
	case "participant remove":
		fn = c.participantRemove
	case "participant mute":
		fn = c.participantMute
	case "egress start":
		fn = c.egressStart
	case "egress list":
		fn = c.egressList
	case "egress stop":
		fn = c.egressStop
	case "dispatch create":
		fn = c.dispatchCreate
	case "dispatch list":
		fn = c.dispatchList
	case "dispatch delete":
		fn = c.dispatchDelete
	case "load-test ":
		fn = c.loadTest
	case "help ", "-h ", "--help ":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", strings.TrimSpace(cmd+" "+sub), usage)
		return 2
	}
	err := fn(rest)
	var ue usageError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &ue):
		fmt.Fprintln(stderr, "error:", err)
		return 2
	case errors.Is(err, errFailed):
		return 1
	default:
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
}

// usageError is a bad invocation (exit code 2).
type usageError string

func (e usageError) Error() string { return string(e) }

// errFailed means the command already reported its failure (exit code 1).
var errFailed = errors.New("failed")

type cli struct {
	ctx  context.Context
	out  io.Writer
	errw io.Writer

	url, key, secret string
	jsonOut          bool
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// flags returns a flag set with the connection flags (when conn) and -json.
func (c *cli) flags(name, synopsis string, conn bool) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.errw)
	if conn {
		fs.StringVar(&c.url, "url", envOr("RUVYRA_URL", "http://localhost:7880"), "server URL (env RUVYRA_URL)")
		fs.StringVar(&c.key, "api-key", envOr("RUVYRA_API_KEY", "devkey"), "API key (env RUVYRA_API_KEY)")
		fs.StringVar(&c.secret, "api-secret", envOr("RUVYRA_API_SECRET", "secret"), "API secret (env RUVYRA_API_SECRET)")
		fs.BoolVar(&c.jsonOut, "json", false, "print JSON instead of a table")
	}
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: ruvyra %s\n\nFlags:\n", synopsis)
		fs.PrintDefaults()
	}
	return fs
}

// parse parses flags that may appear before or after positional arguments
// (the standard flag package stops at the first positional one).
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func (c *cli) rooms() *ruvyra.RoomServiceClient {
	return ruvyra.NewRoomServiceClient(c.url, c.key, c.secret)
}

func (c *cli) dispatch() *ruvyra.AgentDispatchClient {
	return ruvyra.NewAgentDispatchClient(c.url, c.key, c.secret)
}

func (c *cli) egress() *ruvyra.EgressClient {
	return ruvyra.NewEgressClient(c.url, c.key, c.secret)
}

func (c *cli) printJSON(v any) error {
	enc := json.NewEncoder(c.out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (c *cli) loadTest(args []string) error {
	fs := c.flags("load-test", "load-test [flags]\n\nExample: 10 calls of 4 people for 1 minute:\n  ruvyra load-test -rooms 10 -publishers 4 -duration 1m", true)
	var lc loadtest.Config
	fs.IntVar(&lc.Rooms, "rooms", 1, "number of concurrent calls (rooms)")
	fs.IntVar(&lc.Publishers, "publishers", 2, "participants per call that send audio/video and receive the others")
	fs.IntVar(&lc.Subscribers, "subscribers", 0, "receive-only participants per call")
	fs.BoolVar(&lc.Audio, "audio", true, "publishers send audio (~48 kbps)")
	fs.BoolVar(&lc.Video, "video", true, "publishers send video")
	fs.IntVar(&lc.VideoBitrate, "video-bitrate", 500, "video bitrate per publisher, kbps")
	fs.DurationVar(&lc.Duration, "duration", 30*time.Second, "how long to hold the load after everyone joined")
	fs.DurationVar(&lc.Ramp, "ramp", 100*time.Millisecond, "delay between joins")
	logLevel := fs.String("log-level", "off", "client SDK log level: off|error|warn|info|debug (stderr)")
	fs.StringVar(&lc.RoomPrefix, "room-prefix", "load", "room names are <prefix>-0, <prefix>-1, ...")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	lc.URL, lc.APIKey, lc.APISecret = c.url, c.key, c.secret
	if *logLevel != "off" {
		var lvl slog.Level
		if err := lvl.UnmarshalText([]byte(*logLevel)); err != nil {
			return usageError("bad -log-level: " + err.Error())
		}
		lc.Logger = slog.New(slog.NewTextHandler(c.errw, &slog.HandlerOptions{Level: lvl}))
	}
	lc.Progress = c.out
	total := lc.Rooms * (lc.Publishers + lc.Subscribers)
	fmt.Fprintf(c.out, "joining %d participants in %d rooms (ramp %v), then holding for %v. Ctrl-C stops early.\n",
		total, lc.Rooms, lc.Ramp, lc.Duration)

	res, err := loadtest.Run(c.ctx, lc)
	if res != nil {
		res.Print(c.out)
	}
	if err != nil && c.ctx.Err() == nil {
		return err
	}
	if res == nil || !res.OK() {
		return errFailed
	}
	return nil
}
