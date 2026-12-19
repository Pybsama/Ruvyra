// Command ruvyra-server runs the Ruvyra media server.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/logger"
	"github.com/sonambharti/Ruvyra/pkg/service"
	"github.com/sonambharti/Ruvyra/pkg/version"
)

func main() {
	var (
		configFile  = flag.String("config", "", "path to YAML config file")
		dev         = flag.Bool("dev", false, "development mode (keys devkey/secret, debug logs)")
		nodeIP      = flag.String("node-ip", "", "public IP announced in ICE candidates")
		bind        = flag.String("bind", "", "comma-separated bind addresses")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println(version.Version)
		return
	}

	var binds []string
	if *bind != "" {
		binds = strings.Split(*bind, ",")
	}
	cfg, err := config.Load(config.LoadOptions{File: *configFile, Dev: *dev, NodeIP: *nodeIP, Bind: binds})
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		os.Exit(1)
	}
	log := logger.Init(logger.Options{Level: cfg.LogLevel, JSON: !cfg.Development})
	if cfg.KeyFileInsecure() {
		log.Warn("key_file is readable by group/others; restrict it to 0600")
	}
	if cfg.Development {
		log.Warn("development mode: API key 'devkey', secret 'secret'. Do not use in production.")
	}

	srv, err := service.NewServer(cfg, log)
	if err != nil {
		log.Error("failed to create server", "error", err)
		os.Exit(1)
	}
	if err := srv.Start(); err != nil {
		log.Error("failed to start server", "error", err)
		os.Exit(1)
	}
	log.Info("ruvyra started", "version", version.Version, "port", cfg.Port)

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	log.Info("shutting down: draining rooms (signal again to close them now)", "timeout", cfg.ShutdownTimeout.D())
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-sig
		log.Warn("closing rooms now (signal again to exit immediately)")
		cancel()
		<-sig
		log.Warn("forced exit")
		os.Exit(1)
	}()
	srv.Stop(ctx)
	log.Info("stopped")
}
