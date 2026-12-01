package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tendant/qifa/internal/config"
)

func TestRunNoArgsPrintsUsage(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	if err := Run(context.Background(), nil, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	// Assert the shape, not the exact wording: the usage line has already
	// gained a "-c config.yaml" since this test was written, and a cosmetic
	// tweak should not fail the suite. What matters is that no-args prints
	// usage and lists the verbs.
	out := stdout.String()
	if !strings.HasPrefix(out, "usage: qifa") {
		t.Fatalf("expected a usage line, got: %q", out)
	}
	for _, verb := range []string{"deploy", "rollback", "doctor", "proxy"} {
		if !strings.Contains(out, "\n  "+verb) {
			t.Errorf("usage does not list %q:\n%s", verb, out)
		}
	}
}

func TestRunInitWritesSample(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "qifa.yaml")

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if err := Run(context.Background(), []string{"init", path}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "wrote starter config") {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
}

// init never replaces a config someone has edited unless told to.
func TestRunInitRefusesToOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qifa.yaml")
	if err := os.WriteFile(path, []byte("service: mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := Run(context.Background(), []string{"init", path}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("init over an existing file: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "service: mine\n" {
		t.Fatalf("the existing file was changed: %q", data)
	}
	if err := Run(context.Background(), []string{"init", "--force", path}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "service: myapp") {
		t.Fatalf("--force did not write the starter: %q", data)
	}
}

// help, -h and --help print usage instead of failing, for everything or one
// command; an exec's own --help goes to the command it runs.
func TestRunHelp(t *testing.T) {
	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}} {
		var stdout, stderr bytes.Buffer
		if err := Run(context.Background(), args, &stdout, &stderr); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if !strings.Contains(stdout.String(), "commands:") {
			t.Errorf("%v printed no command list:\n%s", args, stdout.String())
		}
	}
	for _, args := range [][]string{{"deploy", "--help"}, {"help", "deploy"}, {"proxy", "boot", "-h"}} {
		var stdout, stderr bytes.Buffer
		if err := Run(context.Background(), args, &stdout, &stderr); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if !strings.Contains(stdout.String(), "qifa "+args[0]+" ") && !strings.Contains(stdout.String(), "qifa "+args[1]+" ") {
			t.Errorf("%v did not print that command's usage:\n%s", args, stdout.String())
		}
		if strings.Contains(stdout.String(), "commands:") {
			t.Errorf("%v printed the whole list:\n%s", args, stdout.String())
		}
	}
	var stdout, stderr bytes.Buffer
	if err := Run(context.Background(), []string{"help", "nope"}, &stdout, &stderr); err == nil {
		t.Error("help for an unknown command should fail")
	}
	if wantsHelp([]string{"exec", "ls", "--help"}) || wantsHelp([]string{"exec", "redis", "redis-cli", "-h", "db"}) {
		t.Error("an exec's own flags were taken as a request for qifa's help")
	}
}

func TestRunUnknownCommand(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	err := Run(context.Background(), []string{"nope"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(stdout.String(), "commands:") {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
}

// --host only picks which host's script --print writes; setup itself runs on
// every host, so --host without --print is refused before anything loads.
func TestSetupHostNeedsPrint(t *testing.T) {
	var out, errOut bytes.Buffer
	err := runSetup(context.Background(), []string{"--host", "h1"}, &out, &errOut, "missing.yaml")
	if err == nil || !strings.Contains(err.Error(), "--host goes with --print") {
		t.Fatalf("got %v", err)
	}
	err = runSetup(context.Background(), []string{"--print", "--bogus"}, &out, &errOut, "missing.yaml")
	if err == nil || !strings.Contains(err.Error(), `unknown argument "--bogus"`) {
		t.Fatalf("got %v", err)
	}
}

// init in a project with a Dockerfile, given a host and a domain, writes a
// config that builds that project, deploys it there over SSH and serves it
// at the domain, and that qifa loads.
func TestRunInitShapesTheStarter(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Shop API")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM alpine\nEXPOSE 3000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "qifa.yaml")
	var stdout, stderr bytes.Buffer
	if err := Run(context.Background(), []string{"init", path, "--host", "10.0.0.11", "--domain", "App.Example.com"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	web := cfg.Servers["web"]
	if cfg.Service != "shop-api" || !cfg.Builder.IsPerTarget() || cfg.Builder.Context != dir ||
		web.Hosts[0] != "10.0.0.11" || web.AppPort != 3000 || cfg.Proxy.Host != "app.example.com" {
		t.Errorf("unexpected config: service %q builder %+v hosts %v app_port %d proxy %q",
			cfg.Service, cfg.Builder, web.Hosts, web.AppPort, cfg.Proxy.Host)
	}
	for _, want := range []string{"found a Dockerfile", "listens on 3000", "point DNS for app.example.com"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, stdout.String())
		}
	}
}

// A flag value init cannot write fails before any file is written.
func TestRunInitRejectsBadFlags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qifa.yaml")
	for _, args := range [][]string{
		{"--domain", "https://app.example.com"},
		{"--host", "a b"},
		{"--host"},
		{"--port", "0"},
		{"--port", "http"},
		{"--bogus"},
		{"--image", "nginx", "--repo", "git@github.com:a/b.git"},
		{"--ref", "main"},
		{"--http"},
		{"--env", "NO_VALUE"},
		{"--env", "1BAD=x"},
		{"--env", "A=1", "--env", "A=2"},
		{"--volume", "/data"},
		{"--volume", "/data:relative"},
		{"--health-path", "up"},
		{"--service", "Bad_Name"},
	} {
		var stdout, stderr bytes.Buffer
		if err := Run(context.Background(), append([]string{"init", path}, args...), &stdout, &stderr); err == nil {
			t.Errorf("%v: no error", args)
		}
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("%v: wrote %s", args, path)
		}
	}
}

// The flags a dashboard's setup form gives: a pulled image or a repo built
// on the host, served over plain HTTP at a private name, with a health
// path, volumes and env. --dry-run --json prints the config without writing
// it; without --dry-run it is written, and loads as asked.
func TestRunInitFromFlags(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ops", "glance")
	path := filepath.Join(dir, "qifa.yaml")
	args := []string{"init", path, "--host", "ubuntu@box", "--domain", "glance.10.0.0.1.nip.io", "--http",
		"--image", "glanceapp/glance:latest", "--port", "8080", "--health-path", "/api/healthz",
		"--volume", "/data/glance:/app/config", "--env", "TZ=UTC", "--env", "PORT=8080", "--env", "NOTE=a: b #c", "--json"}

	var stdout, stderr bytes.Buffer
	if err := Run(context.Background(), append(args, "--dry-run"), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	var dry InitResult
	if err := json.Unmarshal(stdout.Bytes(), &dry); err != nil {
		t.Fatalf("%v\n%s", err, stdout.String())
	}
	if dry.Schema != 1 || dry.Written || dry.Service != "glance" || dry.Path != path || !strings.Contains(dry.Config, "glanceapp/glance:latest") || len(dry.Notes) == 0 {
		t.Errorf("dry run: %+v", dry)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatalf("--dry-run created %s", dir)
	}

	stdout.Reset()
	if err := Run(context.Background(), append(args, "--service", "board"), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	var res InitResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil || !res.Written || res.Service != "board" {
		t.Fatalf("%v %+v", err, res)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	web := cfg.Servers["web"]
	if cfg.Service != "board" || cfg.Image != "glanceapp/glance:latest" || cfg.Builder != nil && cfg.Builder.IsPerTarget() ||
		cfg.SSH.User != "ubuntu" || web.Hosts[0] != "box" || web.AppPort != 8080 ||
		cfg.Proxy.Host != "glance.10.0.0.1.nip.io" || cfg.Proxy.SSL || cfg.Healthcheck.Path != "/api/healthz" ||
		len(web.Volumes) != 1 || web.Volumes[0] != "/data/glance:/app/config" ||
		cfg.Env.Clear["TZ"] != "UTC" || cfg.Env.Clear["PORT"] != "8080" || cfg.Env.Clear["NOTE"] != "a: b #c" {
		t.Errorf("unexpected config: %+v", cfg)
	}

	// A repo is built on each host at the ref.
	path = filepath.Join(t.TempDir(), "ui", "qifa.yaml")
	stdout.Reset()
	if err := Run(context.Background(), []string{"init", path, "--host", "box", "--repo", "git@github.com:a/ui.git", "--ref", "main", "--port", "7788"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if cfg, err = config.Load(path); err != nil {
		t.Fatal(err)
	}
	if !cfg.Builder.IsPerTarget() || cfg.Builder.Repo != "git@github.com:a/ui.git" || cfg.Builder.Ref != "main" || cfg.Image != "ui" {
		t.Errorf("repo config: image %q builder %+v", cfg.Image, cfg.Builder)
	}
	if !strings.Contains(stdout.String(), "needs read access to the repo") {
		t.Errorf("output: %s", stdout.String())
	}
}

func TestJSONFlag(t *testing.T) {
	if on, err := jsonFlag(nil); on || err != nil {
		t.Fatalf("no flags: %v %v", on, err)
	}
	if on, err := jsonFlag([]string{"--json"}); !on || err != nil {
		t.Fatalf("--json: %v %v", on, err)
	}
	if _, err := jsonFlag([]string{"--yaml"}); err == nil || !strings.Contains(err.Error(), `unknown flag "--yaml"`) {
		t.Fatalf("unknown flag: %v", err)
	}
}
