// Command egress is the Ruvyra egress worker (Architecture §9): it connects
// to a server's /worker endpoint and records or streams rooms, participants
// and tracks.
//
//	egress -url ws://ruvyra:7880 -api-key KEY -api-secret SECRET \
//	       -out /out -template-dir /opt/ruvyra/template
//
// Every flag also reads an environment variable (RUVYRA_URL, RUVYRA_API_KEY,
// RUVYRA_API_SECRET, RUVYRA_EGRESS_*). Default S3 settings for requests
// that only name a bucket come from RUVYRA_S3_* (see -help).
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/sonambharti/Ruvyra/egress/pipeline"
	"github.com/sonambharti/Ruvyra/egress/upload"
	"github.com/sonambharti/Ruvyra/egress/worker"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/version"
)

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func main() {
	var (
		url       = flag.String("url", env("RUVYRA_URL", "ws://localhost:7880"), "server URL (env RUVYRA_URL)")
		key       = flag.String("api-key", env("RUVYRA_API_KEY", ""), "API key (env RUVYRA_API_KEY)")
		secret    = flag.String("api-secret", env("RUVYRA_API_SECRET", ""), "API secret (env RUVYRA_API_SECRET)")
		dev       = flag.Bool("dev", os.Getenv("RUVYRA_DEV") == "1", "use the development key pair (devkey/secret)")
		capacity  = flag.Float64("capacity", 0, "capacity in cost units: composite 3, participant 2, track 1 (default: CPU count; env RUVYRA_EGRESS_CAPACITY)")
		out       = flag.String("out", env("RUVYRA_EGRESS_OUT", "/out"), "output directory for files without s3 (env RUVYRA_EGRESS_OUT)")
		tmp       = flag.String("tmp", env("RUVYRA_EGRESS_TMP", os.TempDir()), "scratch directory (env RUVYRA_EGRESS_TMP)")
		tmplDir   = flag.String("template-dir", env("RUVYRA_EGRESS_TEMPLATE", ""), "built web template for room composite (egress/template/dist); empty disables composite")
		ffmpeg    = flag.String("ffmpeg", env("RUVYRA_EGRESS_FFMPEG", "ffmpeg"), "ffmpeg binary")
		chromium  = flag.String("chromium", env("RUVYRA_EGRESS_CHROMIUM", "chromium"), "chromium binary")
		width     = flag.Int("width", 1280, "composite width")
		height    = flag.Int("height", 720, "composite height")
		logLevel  = flag.String("log-level", env("RUVYRA_LOG_LEVEL", "info"), "debug|info|warn|error")
		showVer   = flag.Bool("version", false, "print the version")
		startPuls = flag.Bool("start-pulseaudio", true, "start a PulseAudio daemon if none is running (composite audio)")
	)
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "Usage: egress [flags]\n\nDefault S3 settings (for requests that only give a bucket):\n"+
			"  RUVYRA_S3_ENDPOINT, RUVYRA_S3_REGION, RUVYRA_S3_BUCKET, RUVYRA_S3_ACCESS_KEY, RUVYRA_S3_SECRET, RUVYRA_S3_FORCE_PATH_STYLE=1\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVer {
		fmt.Println(version.Version)
		return
	}
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(*logLevel))
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))

	if *dev {
		*key, *secret = config.DevAPIKey, config.DevAPISecret
	}
	if *key == "" || *secret == "" {
		log.Error("api key and secret are required (-api-key/-api-secret or -dev)")
		os.Exit(2)
	}
	if *capacity == 0 {
		if v, err := strconv.ParseFloat(os.Getenv("RUVYRA_EGRESS_CAPACITY"), 64); err == nil {
			*capacity = v
		}
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		log.Error("output directory", "err", err)
		os.Exit(1)
	}

	cfg := pipeline.Config{
		TmpDir:   *tmp,
		Uploads:  upload.Defaults{LocalRoot: *out, S3: s3Defaults()},
		FFmpeg:   *ffmpeg,
		Chromium: *chromium,
		Width:    *width,
		Height:   *height,
		Logger:   log,
	}
	if *tmplDir != "" {
		ts, err := pipeline.NewTemplateServer(*tmplDir)
		if err != nil {
			log.Error("web template", "err", err)
			os.Exit(1)
		}
		defer ts.Close()
		cfg.Template = ts
		if *startPuls {
			ensurePulse(log)
		}
	} else {
		log.Warn("no -template-dir: room composite egress will fail")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	w := worker.New(worker.Config{
		ServerURL: *url, APIKey: *key, APISecret: *secret, Capacity: *capacity,
		NewPipeline: pipeline.NewFactory(cfg), Logger: log,
	})
	log.Info("egress worker starting", "version", version.Version, "server", *url)
	if err := w.Run(ctx); err != nil {
		log.Error("worker stopped", "err", err)
		os.Exit(1)
	}
	log.Info("egress worker stopped")
}

func s3Defaults() *protocol.S3Upload {
	s := &protocol.S3Upload{
		Endpoint:       os.Getenv("RUVYRA_S3_ENDPOINT"),
		Region:         os.Getenv("RUVYRA_S3_REGION"),
		Bucket:         os.Getenv("RUVYRA_S3_BUCKET"),
		AccessKey:      os.Getenv("RUVYRA_S3_ACCESS_KEY"),
		Secret:         os.Getenv("RUVYRA_S3_SECRET"),
		ForcePathStyle: os.Getenv("RUVYRA_S3_FORCE_PATH_STYLE") == "1",
	}
	if *s == (protocol.S3Upload{}) {
		return nil
	}
	return s
}

// ensurePulse starts a PulseAudio daemon for the composite audio sinks.
func ensurePulse(log *slog.Logger) {
	if exec.Command("pactl", "info").Run() == nil {
		return
	}
	cmd := exec.Command("pulseaudio", "--daemonize=yes", "--exit-idle-time=-1", "--disallow-exit", "--log-target=stderr")
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Warn("could not start pulseaudio; composite audio will fail", "err", err, "out", string(out))
		return
	}
	for range 50 {
		if exec.Command("pactl", "info").Run() == nil {
			log.Info("pulseaudio started")
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	log.Warn("pulseaudio did not come up")
}
