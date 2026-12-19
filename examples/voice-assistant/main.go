// Command voice-assistant is a Ruvyra agent that lets people in a room talk
// to an OpenAI Realtime model over WebRTC (Architecture §10).
//
// It registers as agent "voice-assistant" (change with -agent-name). Rooms
// get it through a dispatch: a token's room_config, CreateRoom agents, or
// AgentDispatchService/CreateDispatch, e.g.
//
//	ruvyra token create -room support -identity alice -agent voice-assistant
//
// Configuration (flags or environment):
//
//	RUVYRA_URL, RUVYRA_API_KEY, RUVYRA_API_SECRET   Ruvyra server (-dev: devkey/secret)
//	OPENAI_API_KEY                                     required; never logged
//	OPENAI_BASE_URL                                    default https://api.openai.com/v1
//	OPENAI_REALTIME_MODEL, OPENAI_VOICE                default gpt-realtime-2.1, alloy
//	ASSISTANT_INSTRUCTIONS                             system prompt
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/sdks/go/agents"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	var (
		url       = flag.String("url", env("RUVYRA_URL", "ws://localhost:7880"), "Ruvyra server URL")
		key       = flag.String("api-key", env("RUVYRA_API_KEY", ""), "Ruvyra API key")
		secret    = flag.String("api-secret", env("RUVYRA_API_SECRET", ""), "Ruvyra API secret")
		dev       = flag.Bool("dev", os.Getenv("RUVYRA_DEV") == "1", "use the development key pair (devkey/secret)")
		agentName = flag.String("agent-name", env("AGENT_NAME", "voice-assistant"), "agent name dispatches ask for")
		maxJobs   = flag.Int("max-jobs", 4, "concurrent rooms")
		model     = flag.String("model", env("OPENAI_REALTIME_MODEL", ""), "Realtime model (default gpt-realtime-2.1)")
		voice     = flag.String("voice", env("OPENAI_VOICE", ""), "voice (default alloy)")
		baseURL   = flag.String("openai-base-url", env("OPENAI_BASE_URL", ""), "OpenAI API base URL")
		logLevel  = flag.String("log-level", env("RUVYRA_LOG_LEVEL", "info"), "debug|info|warn|error")
	)
	flag.Parse()
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(*logLevel))
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
	if *dev {
		*key, *secret = config.DevAPIKey, config.DevAPISecret
	}
	openaiKey := os.Getenv("OPENAI_API_KEY")
	if *key == "" || *secret == "" || openaiKey == "" {
		fmt.Fprintln(os.Stderr, "voice-assistant: set RUVYRA_API_KEY/RUVYRA_API_SECRET (or -dev) and OPENAI_API_KEY")
		os.Exit(2)
	}

	a := &Assistant{Log: log, Realtime: RealtimeConfig{
		BaseURL: *baseURL, APIKey: openaiKey, Model: *model, Voice: *voice,
		Instructions: os.Getenv("ASSISTANT_INSTRUCTIONS"),
	}}
	a.Realtime.defaults()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	w := agents.NewWorker(agents.WorkerOptions{
		URL: *url, APIKey: *key, APISecret: *secret, AgentName: *agentName, MaxJobs: *maxJobs,
		Entrypoint: a.Entrypoint, Logger: log,
	})
	log.Info("voice assistant starting", "server", *url, "agent", *agentName, "model", a.Realtime.Model)
	if err := w.Run(ctx); err != nil {
		log.Error("worker stopped", "err", err)
		os.Exit(1)
	}
}
