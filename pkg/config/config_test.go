package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const goodSecret = "0123456789abcdef0123456789abcdef"

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDevMode(t *testing.T) {
	cfg, err := Load(LoadOptions{Dev: true, SkipEnv: true})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Keys[DevAPIKey] != DevAPISecret || cfg.LogLevel != "debug" || !cfg.Room.AutoCreate {
		t.Fatalf("dev defaults not applied: %+v", cfg)
	}
}

func TestNoKeysFails(t *testing.T) {
	if _, err := Load(LoadOptions{SkipEnv: true}); err == nil {
		t.Fatal("expected error without keys")
	}
}

func TestDevKeyRefusedOutsideDev(t *testing.T) {
	_, err := Load(LoadOptions{Body: "keys: {devkey: secret}", SkipEnv: true})
	if err == nil || !strings.Contains(err.Error(), "only allowed with --dev") {
		t.Fatalf("expected dev key refusal, got %v", err)
	}
}

func TestShortSecretRefused(t *testing.T) {
	_, err := Load(LoadOptions{Body: "keys: {APIabc: short}", SkipEnv: true})
	if err == nil || !strings.Contains(err.Error(), "at least") {
		t.Fatalf("expected short secret error, got %v", err)
	}
}

func TestPrecedence(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(file, []byte("port: 9000\nlog_level: warn\nkeys: {APIfile: "+goodSecret+"}\nshutdown_timeout: 5s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(LoadOptions{
		File: file,
		Body: "port: 9001\n",
		Getenv: env(map[string]string{
			"RUVYRA_PORT":          "9002",
			"RUVYRA_KEYS":          "APIenv: " + goodSecret,
			"RUVYRA_REDIS_ADDRESS": "redis:6379",
		}),
		NodeIP: "1.2.3.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 9002 {
		t.Errorf("port = %d, want env override 9002", cfg.Port)
	}
	if cfg.LogLevel != "warn" {
		t.Errorf("log level from file lost: %s", cfg.LogLevel)
	}
	if _, ok := cfg.Keys["APIenv"]; !ok || len(cfg.Keys) != 1 {
		t.Errorf("env keys should replace file keys: %v", cfg.Keys)
	}
	if !cfg.Redis.IsConfigured() || cfg.RTC.NodeIP != "1.2.3.4" {
		t.Errorf("redis/node ip overrides missing")
	}
	if cfg.ShutdownTimeout.D() != 5*time.Second {
		t.Errorf("shutdown timeout = %v", cfg.ShutdownTimeout.D())
	}
}

func TestUnknownFieldRejected(t *testing.T) {
	_, err := Load(LoadOptions{Body: "keys: {APIa: " + goodSecret + "}\nbogus: 1\n", SkipEnv: true})
	if err == nil {
		t.Fatal("expected unknown field error")
	}
}

func TestOptionValidation(t *testing.T) {
	for body, ok := range map[string]bool{
		"pprof_port: 6060\n":             true,
		"pprof_port: 7880\n":             false, // the main port
		"pprof_port: 70000\n":            false,
		"rtc: {use_external_ip: true}\n": false, // not implemented: must not be silently ignored
	} {
		_, err := Load(LoadOptions{Body: "keys: {APIa: " + goodSecret + "}\n" + body, SkipEnv: true})
		if (err == nil) != ok {
			t.Errorf("%q: err = %v", body, err)
		}
	}
}

func TestParseKeys(t *testing.T) {
	k, err := ParseKeys("a: x, b: y\nc:z")
	if err != nil || len(k) != 3 || k["c"] != "z" {
		t.Fatalf("got %v %v", k, err)
	}
	if _, err := ParseKeys("novalue"); err == nil {
		t.Fatal("expected error")
	}
}

func TestWebhookValidation(t *testing.T) {
	body := "keys: {APIa: " + goodSecret + "}\nwebhook: {api_key: APIb, urls: [ftp://x]}\n"
	_, err := Load(LoadOptions{Body: body, SkipEnv: true})
	if err == nil || !strings.Contains(err.Error(), "not found in keys") || !strings.Contains(err.Error(), "invalid url") {
		t.Fatalf("expected webhook errors, got %v", err)
	}
}

func TestClusterSecretDeterministic(t *testing.T) {
	c := &Config{Keys: map[string]string{"b": "2", "a": "1"}}
	if c.ClusterSecret() != "1" {
		t.Fatal("expected smallest key's secret")
	}
	c.InternalSecret = "x"
	if c.ClusterSecret() != "x" {
		t.Fatal("expected internal secret")
	}
}
