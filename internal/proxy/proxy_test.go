package proxy

import (
	"strings"
	"testing"
	"time"

	"github.com/tendant/qifa/internal/config"
)

func TestDeployCommandIncludesConfiguredFlags(t *testing.T) {
	tlsRedirect := false
	forwardHeaders := true
	stripPathPrefix := false

	p := &KamalProxy{
		app: config.Proxy{
			Host:          "app.example.com",
			Hosts:         []string{"www.example.com"},
			DeployTimeout: 45 * time.Second,
			DrainTimeout:  20 * time.Second,
			TargetTimeout: 15 * time.Second,
			SSL:           true,
			TLSRedirect:   &tlsRedirect,
			TLS: &config.TLS{
				Source:  "kamal",
				Staging: true,
			},
			ForwardHeaders:  &forwardHeaders,
			PathPrefixes:    []string{"/", "/api"},
			StripPathPrefix: &stripPathPrefix,
			Healthcheck: config.Healthcheck{
				Path:     "/ready",
				Interval: 3 * time.Second,
				Timeout:  4 * time.Second,
			},
		},
	}

	command := p.deployCommand(Target{
		Service: "app",
		Host:    "172.18.0.5",
		Port:    3000,
	})

	for _, fragment := range []string{
		"kamal-proxy deploy 'app'",
		"--host 'app.example.com'",
		"--host 'www.example.com'",
		"--target '172.18.0.5:3000'",
		"--health-check-path '/ready'",
		"--health-check-interval '3s'",
		"--health-check-timeout '4s'",
		"--deploy-timeout '45s'",
		"--drain-timeout '20s'",
		"--target-timeout '15s'",
		"--tls",
		"--tls-redirect=false",
		"--tls-staging",
		"--forward-headers=true",
		"--path-prefix '/'",
		"--path-prefix '/api'",
		"--strip-path-prefix=false",
	} {
		if !strings.Contains(command, fragment) {
			t.Fatalf("missing fragment %q in %q", fragment, command)
		}
	}
}

func TestDeployCommandTLSSources(t *testing.T) {
	tests := []struct {
		name    string
		tls     *config.TLS
		want    []string
		notWant []string
	}{
		{
			name: "source kamal staging false omits --tls-staging",
			tls:  &config.TLS{Source: "kamal"},
			want: []string{"--tls"},
			notWant: []string{
				"--tls-staging",
				"--tls-certificate-path",
				"--tls-private-key-path",
			},
		},
		{
			name: "source qifa derives container paths from host",
			tls:  &config.TLS{Source: "qifa", Provider: "cloudflare"},
			want: []string{
				"--tls",
				"--tls-certificate-path '/home/kamal-proxy/.config/kamal-proxy/qifa/certificates/app.example.com.crt'",
				"--tls-private-key-path '/home/kamal-proxy/.config/kamal-proxy/qifa/certificates/app.example.com.key'",
			},
			notWant: []string{"--tls-staging"},
		},
		{
			name: "source static passes user-supplied paths verbatim",
			tls: &config.TLS{
				Source:   "static",
				CertPath: "/etc/ssl/foo.crt",
				KeyPath:  "/etc/ssl/foo.key",
			},
			want: []string{
				"--tls",
				"--tls-certificate-path '/etc/ssl/foo.crt'",
				"--tls-private-key-path '/etc/ssl/foo.key'",
			},
			notWant: []string{"--tls-staging"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &KamalProxy{
				app: config.Proxy{
					Host: "app.example.com",
					SSL:  true,
					TLS:  tc.tls,
				},
			}
			cmd := p.deployCommand(Target{Service: "app", Host: "172.18.0.5", Port: 3000})
			for _, w := range tc.want {
				if !strings.Contains(cmd, w) {
					t.Errorf("missing %q in %q", w, cmd)
				}
			}
			for _, n := range tc.notWant {
				if strings.Contains(cmd, n) {
					t.Errorf("unexpected %q in %q", n, cmd)
				}
			}
		})
	}
}

func TestDeployCommandSSLDisabledOmitsTLSFlags(t *testing.T) {
	p := &KamalProxy{
		app: config.Proxy{
			Host: "app.example.com",
			SSL:  false,
			TLS:  &config.TLS{Source: "kamal", Staging: true},
		},
	}
	cmd := p.deployCommand(Target{Service: "app", Host: "172.18.0.5", Port: 3000})
	for _, n := range []string{"--tls", "--tls-staging", "--tls-certificate-path"} {
		if strings.Contains(cmd, n) {
			t.Errorf("unexpected %q in %q (SSL: false)", n, cmd)
		}
	}
}

func TestBootCommandWithBindIPs(t *testing.T) {
	tests := []struct {
		name    string
		bindIPs []string
		want    []string // fragments that must appear
		notWant []string // fragments that must NOT appear
	}{
		{
			name:    "no bind_ips defaults to 0.0.0.0",
			bindIPs: nil,
			want:    []string{"-p 80:80", "-p 443:443"},
			notWant: []string{":80:80"},
		},
		{
			name:    "single IPv4",
			bindIPs: []string{"192.168.1.5"},
			want:    []string{"-p 192.168.1.5:80:80", "-p 192.168.1.5:443:443"},
			notWant: []string{"-p 80:80", "-p 443:443"},
		},
		{
			name:    "multiple IPv4 (e.g. public + internal NIC)",
			bindIPs: []string{"1.2.3.4", "192.168.1.5"},
			want: []string{
				"-p 1.2.3.4:80:80", "-p 1.2.3.4:443:443",
				"-p 192.168.1.5:80:80", "-p 192.168.1.5:443:443",
			},
		},
		{
			name:    "IPv6 wrapped in brackets",
			bindIPs: []string{"::1"},
			want:    []string{"-p [::1]:80:80", "-p [::1]:443:443"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &KamalProxy{
				boot: config.ProxyBoot{
					HTTPPort:      80,
					HTTPSPort:     443,
					Image:         "basecamp/kamal-proxy",
					Network:       "kamal",
					StateVolume:   "kamal-proxy-config",
					AppsConfigDir: ".kamal/proxy/apps-config",
					BindIPs:       tt.bindIPs,
				},
			}
			cmd := p.bootCommand()
			for _, want := range tt.want {
				if !strings.Contains(cmd, want) {
					t.Errorf("missing %q in %q", want, cmd)
				}
			}
			for _, notWant := range tt.notWant {
				if strings.Contains(cmd, notWant) {
					t.Errorf("unexpected %q in %q", notWant, cmd)
				}
			}
		})
	}
}

func TestBootCommandUsesConfiguredPorts(t *testing.T) {
	p := &KamalProxy{
		boot: config.ProxyBoot{
			HTTPPort:      8080,
			HTTPSPort:     8443,
			Image:         "basecamp/kamal-proxy",
			Version:       "v0.10.2",
			Network:       "kamal",
			StateVolume:   "kamal-proxy-config",
			AppsConfigDir: ".kamal/proxy/apps-config",
		},
	}

	command := p.bootCommand()
	for _, fragment := range []string{
		"docker network create 'kamal'",
		`mkdir -p "$HOME"/'.kamal/proxy/apps-config'`,
		"-p 8080:80",
		"-p 8443:443",
		"--network 'kamal'",
		"--volume 'kamal-proxy-config:/home/kamal-proxy/.config/kamal-proxy'",
		`--volume "$HOME"/'.kamal/proxy/apps-config:/home/kamal-proxy/.apps-config'`,
		"--log-driver json-file --log-opt max-size=10m",
		"kamal-proxy run",
		"basecamp/kamal-proxy:v0.10.2",
	} {
		if !strings.Contains(command, fragment) {
			t.Fatalf("missing fragment %q in %q", fragment, command)
		}
	}
}

// A relative apps_config_dir — the default — must reach docker as a path, not
// as a volume name: docker reads a relative --volume source as a named volume
// and rejects any name containing "/", so `qifa proxy boot` failed outright
// with the shipped defaults.
func TestBootCommandAnchorsRelativeAppsConfigDirToHome(t *testing.T) {
	p := &KamalProxy{boot: config.ProxyBoot{AppsConfigDir: ".kamal/proxy/apps-config"}}
	command := p.bootCommand()

	if strings.Contains(command, "--volume '.kamal/proxy/apps-config:") {
		t.Fatalf("relative volume source would be read as a volume name:\n%s", command)
	}
	want := `--volume "$HOME"/'.kamal/proxy/apps-config:/home/kamal-proxy/.apps-config'`
	if !strings.Contains(command, want) {
		t.Fatalf("missing %q in:\n%s", want, command)
	}
}

func TestBootCommandKeepsAbsoluteAppsConfigDir(t *testing.T) {
	p := &KamalProxy{boot: config.ProxyBoot{AppsConfigDir: "/srv/qifa/apps-config"}}
	command := p.bootCommand()

	for _, want := range []string{
		"mkdir -p '/srv/qifa/apps-config'",
		"--volume '/srv/qifa/apps-config:/home/kamal-proxy/.apps-config'",
	} {
		if !strings.Contains(command, want) {
			t.Fatalf("missing %q in:\n%s", want, command)
		}
	}
	if strings.Contains(command, `"$HOME"/'/srv`) {
		t.Fatalf("absolute path must not be anchored to $HOME:\n%s", command)
	}
}

// A ~/ path means the same thing as a relative one and must expand the same
// way; docker would otherwise get a literal "~" directory.
func TestBootCommandExpandsTildeAppsConfigDir(t *testing.T) {
	p := &KamalProxy{boot: config.ProxyBoot{AppsConfigDir: "~/qifa/apps-config"}}
	command := p.bootCommand()

	want := `--volume "$HOME"/'qifa/apps-config:/home/kamal-proxy/.apps-config'`
	if !strings.Contains(command, want) {
		t.Fatalf("missing %q in:\n%s", want, command)
	}
}

// A service that authenticates every path it serves answers a probe with 401,
// and kamal-proxy treats anything outside 2xx as unhealthy — so the deploy
// fails on a container working exactly as intended. health_check.port sends
// the probe somewhere else while traffic still goes to the target port.
func TestHealthCheckPortIsPassedOnlyWhenSet(t *testing.T) {
	for _, tc := range []struct {
		name string
		port int
		want bool
	}{
		{"unset leaves kamal-proxy's default of the target port", 0, false},
		{"set sends the probe to that port instead", 9090, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &KamalProxy{
				app: config.Proxy{
					Host: "app.example.com",
					Healthcheck: config.Healthcheck{
						Path: "/metrics", Interval: time.Second, Timeout: 2 * time.Second,
						Port: tc.port,
					},
				},
			}
			cmd := p.deployCommand(Target{Service: "svc", Host: "svc-web-1", Port: 8081})
			if got := strings.Contains(cmd, "--health-check-port 9090"); got != tc.want {
				t.Fatalf("--health-check-port present = %v, want %v\n%s", got, tc.want, cmd)
			}
			// Traffic is unaffected either way: only the probe moves.
			if !strings.Contains(cmd, "--target 'svc-web-1:8081'") {
				t.Errorf("target port changed:\n%s", cmd)
			}
		})
	}
}

func TestNativeDeployArgsUseServerACMECache(t *testing.T) {
	app := config.Proxy{Host: "app.example.com", SSL: true, TLS: &config.TLS{Source: "kamal"}}
	k := NewNative(nil, app)
	args := k.deployArgs(Target{Service: "app", Host: "127.0.0.1", Port: 8080})
	if !strings.Contains(args, "--tls-acme-cache-path '/var/lib/qifa-proxy/.config/kamal-proxy/certs'") {
		t.Fatalf("native deploy must pin the server's ACME cache: %s", args)
	}
	if !strings.Contains(args, "--target '127.0.0.1:8080'") || strings.HasPrefix(args, "kamal-proxy") {
		t.Fatalf("args: %s", args)
	}
	// The container proxy keeps kamal-proxy's own default.
	if strings.Contains(New(nil, app, config.ProxyBoot{}).deployCommand(Target{Service: "app", Host: "c", Port: 1}), "acme-cache") {
		t.Fatal("container proxy should not pass an ACME cache path")
	}
}

// tls.source: qifa reads certificates from the native proxy's store, not
// from the container's mount.
func TestNativeQifaCertPaths(t *testing.T) {
	app := config.Proxy{Host: "app.example.com", SSL: true, TLS: &config.TLS{Source: "qifa", Provider: "cloudflare"}}
	args := NewNative(nil, app).deployArgs(Target{Service: "app", Host: "127.0.0.1", Port: 8080})
	if !strings.Contains(args, "--tls-certificate-path '/var/lib/qifa-proxy/qifa/certificates/app.example.com.crt'") ||
		!strings.Contains(args, "--tls-private-key-path '/var/lib/qifa-proxy/qifa/certificates/app.example.com.key'") {
		t.Fatalf("native qifa cert paths: %s", args)
	}
	if !strings.Contains(New(nil, app, config.ProxyBoot{}).deployCommand(Target{Service: "app", Host: "c", Port: 1}), QifaCertRootInContainer) {
		t.Fatal("container proxy must keep reading the volume path")
	}
}
