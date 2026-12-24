package deploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tendant/qifa/internal/config"
	"github.com/tendant/qifa/internal/ssh"
)

func TestDoctorTargetsCoverEveryHostAndSayWhy(t *testing.T) {
	d := &Deployer{cfg: &config.Config{
		Service: "testapp",
		Image:   "ghcr.io/acme/app:v1",
		Servers: map[string]config.Server{
			"web":    {Hosts: []string{"10.0.0.11", "10.0.0.12"}},
			"worker": {Hosts: []string{"10.0.0.12"}},
		},
		ProxyBoot:   config.ProxyBoot{Hosts: []string{"10.0.0.11"}},
		Accessories: map[string]config.Accessory{"db": {Host: "10.0.0.13"}},
		Builder:     &config.Builder{Host: "10.0.0.14"},
	}}

	targets := d.doctorTargets()
	if len(targets) != 4 {
		t.Fatalf("want 4 distinct hosts, got %d: %+v", len(targets), targets)
	}
	// Sorted, so the order is stable across runs.
	if targets[0].host != "10.0.0.11" || targets[3].host != "10.0.0.14" {
		t.Fatalf("hosts are not sorted: %+v", targets)
	}
	// A host serving two roles is listed once, with both reasons.
	roles := strings.Join(targets[1].roles, ",")
	if !strings.Contains(roles, "app/web") || !strings.Contains(roles, "app/worker") {
		t.Fatalf("10.0.0.12 should list both roles, got %q", roles)
	}
	if got := strings.Join(targets[0].roles, ","); !strings.Contains(got, "proxy") {
		t.Fatalf("10.0.0.11 should be flagged as a proxy host, got %q", got)
	}
	if got := strings.Join(targets[3].roles, ","); got != "builder" {
		t.Fatalf("10.0.0.14 should be the builder, got %q", got)
	}
}

func TestDoctorTargetsSkipsBlankHosts(t *testing.T) {
	d := &Deployer{cfg: &config.Config{
		Servers:     map[string]config.Server{"web": {Hosts: []string{"10.0.0.11"}}},
		Accessories: map[string]config.Accessory{"db": {}}, // no host set
	}}
	targets := d.doctorTargets()
	if len(targets) != 1 {
		t.Fatalf("want 1 host, got %+v", targets)
	}
}

// A container that dies at startup is usually looking for an accessory that is
// not running — and since accessories are booted separately from app deploys,
// nothing else in the failure output mentions them.
func TestFormatAccessoryState(t *testing.T) {
	cases := []struct {
		name      string
		state     string
		err       error
		wantParts []string
	}{
		{
			name:      "missing container",
			err:       errors.New("Error: No such object"),
			wantParts: []string{"no container xiaoxiang-liver-accessory-postgres", "qifa accessory boot postgres"},
		},
		{
			name:      "never booted, empty state",
			state:     "",
			wantParts: []string{"no container", "accessory boot postgres"},
		},
		{
			name:      "stopped",
			state:     "exited exit=1 error=",
			wantParts: []string{"exited exit=1", "accessory boot postgres"},
		},
		{
			name:      "healthy",
			state:     "running exit=0 error=",
			wantParts: []string{"running"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatAccessoryState("postgres", "xiaoxiang-liver-accessory-postgres", tc.state, tc.err)
			for _, want := range tc.wantParts {
				if !strings.Contains(got, want) {
					t.Errorf("line %q is missing %q", got, want)
				}
			}
			if tc.name == "healthy" && strings.Contains(got, "accessory boot") {
				t.Errorf("a running accessory needs no fix suggestion: %q", got)
			}
		})
	}
}

// Printing https:// for an app served over plain HTTP points people at a port
// with no certificate behind it — the confusion this exists to avoid.
func TestProxyURL(t *testing.T) {
	cases := []struct {
		name                string
		host                string
		ssl                 bool
		httpPort, httpsPort int
		want                string
	}{
		{name: "plain http on 80", host: "app.example.com", httpPort: 80, httpsPort: 443, want: "http://app.example.com/"},
		{name: "tls on 443", host: "app.example.com", ssl: true, httpPort: 80, httpsPort: 443, want: "https://app.example.com/"},
		{name: "http on a non-default port", host: "app.example.com", httpPort: 8080, httpsPort: 443, want: "http://app.example.com:8080/"},
		{name: "tls on a non-default port", host: "app.example.com", ssl: true, httpPort: 80, httpsPort: 8443, want: "https://app.example.com:8443/"},
		{name: "unset ports fall back to the standard ones", host: "app.example.com", want: "http://app.example.com/"},
		{name: "host already carrying a port keeps it", host: "10.0.0.11:64600", httpPort: 6000, httpsPort: 443, want: "http://10.0.0.11:64600/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := proxyURL(tc.host, tc.ssl, tc.httpPort, tc.httpsPort); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// An image each host builds is never pulled, so doctor does not ask the
// registry for it (and touches no host to find out).
func TestDoctorSkipsTheRegistryForPerTargetBuilds(t *testing.T) {
	d := &Deployer{cfg: &config.Config{
		Image:   "hello",
		Builder: &config.Builder{Host: config.BuilderHostPerTarget, Context: "."},
	}}
	c := d.doctorRegistryAuth(t.Context(), "10.0.0.11", "hello")
	if c.Status != "info" || !strings.Contains(c.Detail, "per_target") {
		t.Errorf("got %+v", c)
	}
}

// A slow mirror can outlast the manifest lookup while pulls work, so running
// out of time is a warning. An answer that says no is still a failure.
func TestDoctorRegistryTimeoutIsAWarning(t *testing.T) {
	cases := []struct {
		name, docker string
		timeout      time.Duration
		status, want string
	}{
		{"timeout", "exec sleep 3", 200 * time.Millisecond, "warn", "within 200ms"},
		{"denied", "echo 'denied: not in the allowlist' >&2; exit 1", 30 * time.Second, "FAIL", "denied"},
		{"ok", "exit 0", 30 * time.Second, "ok", "reachable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := doctorWithFakeDocker(t, tc.docker, tc.timeout)
			c := d.doctorRegistryAuth(t.Context(), ssh.LocalHost, "example.com/app:v1")
			if c.Status != tc.status || !strings.Contains(c.Detail, tc.want) {
				t.Errorf("got %+v, want %s containing %q", c, tc.status, tc.want)
			}
		})
	}
}

// When the caller gives up, the check did not time out by itself.
func TestDoctorRegistryCallerCancelIsNotATimeout(t *testing.T) {
	d := doctorWithFakeDocker(t, "exec sleep 3", 30*time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if c := d.doctorRegistryAuth(ctx, ssh.LocalHost, "example.com/app:v1"); c.Status != "FAIL" {
		t.Errorf("got %+v, want FAIL", c)
	}
}

// doctorWithFakeDocker puts a docker that runs script first on PATH, for
// checks on the local host, and sets the manifest lookup's timeout.
func doctorWithFakeDocker(t *testing.T, script string, timeout time.Duration) *Deployer {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := registryCheckTimeout
	registryCheckTimeout = timeout
	t.Cleanup(func() { registryCheckTimeout = old })
	return &Deployer{cfg: &config.Config{Image: "example.com/app:v1"}, ssh: &ssh.Client{}}
}
