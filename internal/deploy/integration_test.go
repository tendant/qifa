package deploy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tendant/qifa/internal/config"
	sshpkg "github.com/tendant/qifa/internal/ssh"
	"github.com/tendant/qifa/internal/state"
)

func TestDeployerEndToEndWithLocalSSH(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		source   string
		image    string
		registry config.Registry
		expect   []string
		reject   []string
	}{
		{
			name:   "local registry",
			source: "local",
			image:  "registry.example.com/testapp",
			registry: config.Registry{
				Server:      "registry.example.com",
				Username:    "reg",
				PasswordEnv: "REGISTRY_PASSWORD",
			},
			expect: []string{"build", "push push registry.example.com/testapp:", "pull pull registry.example.com/testapp:", "run"},
		},
		{
			name:   "remote registry",
			host:   "127.0.0.1:%PORT%",
			source: "local",
			image:  "registry.example.com/testapp",
			registry: config.Registry{
				Server:      "registry.example.com",
				Username:    "reg",
				PasswordEnv: "REGISTRY_PASSWORD",
			},
			expect: []string{"build", "push push registry.example.com/testapp:", "pull pull registry.example.com/testapp:", "run"},
		},
		{
			name:   "per target local",
			host:   config.BuilderHostPerTarget,
			source: "local",
			image:  "testapp",
			expect: []string{"build", "run"},
			reject: []string{"push push testapp:", "pull pull testapp:"},
		},
		{
			name:   "local registry git",
			source: "git",
			image:  "registry.example.com/testapp",
			registry: config.Registry{
				Server:      "registry.example.com",
				Username:    "reg",
				PasswordEnv: "REGISTRY_PASSWORD",
			},
			expect: []string{"clone", "checkout", "build", "push push registry.example.com/testapp:", "pull pull registry.example.com/testapp:", "run"},
		},
		{
			name:   "remote registry git",
			host:   "127.0.0.1:%PORT%",
			source: "git",
			image:  "registry.example.com/testapp",
			registry: config.Registry{
				Server:      "registry.example.com",
				Username:    "reg",
				PasswordEnv: "REGISTRY_PASSWORD",
			},
			expect: []string{"clone", "checkout", "build", "push push registry.example.com/testapp:", "pull pull registry.example.com/testapp:", "run"},
		},
		{
			name:   "per target git",
			host:   config.BuilderHostPerTarget,
			source: "git",
			image:  "testapp",
			expect: []string{"clone", "checkout", "build", "run"},
			reject: []string{"push push testapp:", "pull pull testapp:"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			env := newIntegrationEnv(t)
			cfg := env.config(t, tt.host, tt.source, tt.image, tt.registry)
			store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
			if err != nil {
				t.Fatal(err)
			}

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			deployer, err := New(cfg, store, &stdout, &stderr)
			if err != nil {
				t.Fatal(err)
			}

			if err := deployer.ProxyBoot(ctx); err != nil {
				t.Fatalf("proxy boot failed: %v", err)
			}

			if err := deployer.Deploy(ctx); err != nil {
				t.Fatalf(
					"deploy failed: %v\nstdout:\n%s\nstderr:\n%s\ndocker calls:\n%s\nproxy calls:\n%s\nsshd log:\n%s",
					err,
					stdout.String(),
					stderr.String(),
					readIfExists(filepath.Join(env.stateDir, "docker_calls.log")),
					readIfExists(filepath.Join(env.stateDir, "proxy_calls.log")),
					readIfExists(filepath.Join(env.root, "sshd.log")),
				)
			}
			time.Sleep(1100 * time.Millisecond) // ensure resolveVersion timestamp differs
			if err := deployer.Deploy(ctx); err != nil {
				t.Fatalf("second deploy failed: %v", err)
			}

			var execOut bytes.Buffer
			if err := deployer.Exec(ctx, "printf hello", &execOut); err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(execOut.String()) != "hello" {
				t.Fatalf("unexpected exec output: %q", execOut.String())
			}

			var logsOut bytes.Buffer
			if err := deployer.Logs(ctx, 200, false, &logsOut); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(logsOut.String(), "image="+tt.image+":") {
				t.Fatalf("unexpected logs output: %q", logsOut.String())
			}

			if err := deployer.AccessoryBoot(ctx, "redis"); err != nil {
				t.Fatal(err)
			}
			var accessoryLogs bytes.Buffer
			if err := deployer.AccessoryLogs(ctx, "redis", &accessoryLogs); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(accessoryLogs.String(), "image=redis:7") {
				t.Fatalf("unexpected accessory logs: %q", accessoryLogs.String())
			}

			var statusOut bytes.Buffer
			if err := deployer.Status(ctx, &statusOut); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(statusOut.String(), "Succeeded") {
				t.Fatalf("unexpected status output: %q", statusOut.String())
			}

			if err := deployer.Rollback(ctx, ""); err != nil {
				t.Fatal(err)
			}

			hookCalls, err := os.ReadFile(filepath.Join(env.stateDir, "hook_calls.log"))
			if err != nil {
				t.Fatal(err)
			}
			hooks := string(hookCalls)
			for _, expected := range []string{"pre_build", "post_deploy", "pre_rollback"} {
				if !strings.Contains(hooks, expected) {
					t.Fatalf("missing hook call %q in %q", expected, hooks)
				}
			}

			dockerCalls, err := os.ReadFile(filepath.Join(env.stateDir, "docker_calls.log"))
			if err != nil {
				t.Fatal(err)
			}
			calls := string(dockerCalls) + readIfExists(filepath.Join(env.stateDir, "git_calls.log"))
			for _, expected := range tt.expect {
				if !strings.Contains(calls, expected) {
					t.Fatalf("missing docker call %q in %q", expected, calls)
				}
			}
			for _, rejected := range tt.reject {
				if strings.Contains(calls, rejected) {
					t.Fatalf("unexpected docker call %q in %q", rejected, calls)
				}
			}

			registryConfig, err := os.ReadFile(filepath.Join(env.root, "home", ".docker", "config.json"))
			if err == nil && len(registryConfig) > 0 {
				t.Fatalf("expected auth to avoid mutating home docker config, found %q", string(registryConfig))
			}

			proxyCalls, err := os.ReadFile(filepath.Join(env.stateDir, "proxy_calls.log"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(proxyCalls), "deploy") {
				t.Fatalf("expected proxy deploy call, got %q", string(proxyCalls))
			}

			deployments, _, err := store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if len(deployments) != 3 {
				t.Fatalf("expected two deploys and a rollback record, got %d", len(deployments))
			}
			var sawSucceeded bool
			var sawRolledBack bool
			for _, deployment := range deployments {
				if deployment.Status == state.StatusSucceeded {
					sawSucceeded = true
				}
				if deployment.Status == state.StatusRolledBack {
					sawRolledBack = true
				}
			}
			if !sawSucceeded || !sawRolledBack {
				t.Fatalf("expected succeeded and rolled back states, got %#v", deployments)
			}
		})
	}
}

func TestDeployerExternalImageSkipsBuild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "nginx:1.27-alpine", config.Registry{})
	cfg.Builder = nil // external image — pull-only
	proxyDisabled := false
	web := cfg.Servers["web"]
	web.Port = 19084
	web.AppPort = 80
	web.Proxy = &proxyDisabled
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("deploy failed: %v\ndocker calls:\n%s", err, readIfExists(filepath.Join(env.stateDir, "docker_calls.log")))
	}

	calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	if strings.Contains(calls, "build build") {
		t.Fatalf("external-image deploy should not run docker build, got %q", calls)
	}
	if strings.Contains(calls, "push push") {
		t.Fatalf("external-image deploy should not run docker push, got %q", calls)
	}

	deployments, _, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(deployments) == 0 {
		t.Fatal("expected at least one deployment record")
	}
	last := deployments[len(deployments)-1]
	if matched, _ := regexp.MatchString(`^[0-9a-f]{12}-[0-9a-f]{7}$`, last.Version); !matched {
		t.Fatalf("expected version to be the short digest and the config's fingerprint, got %q", last.Version)
	}
	wantImagePrefix := "nginx@sha256:"
	if !strings.HasPrefix(last.Image, wantImagePrefix) {
		t.Fatalf("expected image to be repo@digest, got %q", last.Image)
	}
	if !strings.Contains(calls, "run -d --restart unless-stopped --name testapp-web-"+last.Version) {
		t.Fatalf("expected container name with short digest %q, got %q", last.Version, calls)
	}
	if !strings.Contains(calls, "--label qifa.version="+last.Version) {
		t.Fatalf("expected version label %q, got %q", last.Version, calls)
	}
}

// A pull that fails for network reasons is the hardest deploy failure to
// debug: the real cause is one line inside pages of progress output on a
// machine the operator is not looking at. Assert that qifa retries it, then
// reports the cause, the fix and the host's own connectivity report.
func TestDeployerFailedPullIsDiagnosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	t.Setenv("QIFA_PULL_RETRIES", "1")
	t.Setenv("QIFA_PULL_RETRY_WAIT", "10ms")

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "registry", "registry.example.com/testapp:v1", config.Registry{})
	cfg.Builder = nil // external image — pull-only
	delete(cfg.Servers, "worker")

	if err := os.WriteFile(filepath.Join(env.stateDir, "fail_pull"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	err = deployer.Deploy(ctx)
	if err == nil {
		t.Fatal("expected the deploy to fail when the host cannot pull")
	}
	message := err.Error()
	for _, want := range []string{
		"pull image registry.example.com/testapp:v1",
		"after 2 attempts",
		"cannot resolve the registry hostname",
		"docker said:",
		"no such host",
		"what to check:",
		"/etc/resolv.conf",
		"host diagnostics",
	} {
		if !strings.Contains(message, want) {
			t.Errorf("error message is missing %q. Full message:\n%s", want, message)
		}
	}

	// The retry has to actually happen, and be visible while it happens.
	calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	if got := strings.Count(calls, "pull pull"); got != 2 {
		t.Errorf("want 2 pull attempts, got %d:\n%s", got, calls)
	}
	if !strings.Contains(stdout.String(), "retrying pull") {
		t.Errorf("the retry should be announced on stdout:\n%s", stdout.String())
	}
}

// An image the host already has must not be fetched again. External images
// are resolved to repo@digest before the rollout, and a digest names exact
// content, so re-pulling one can only cost a registry round trip — and fail
// the deploy when the registry is unreachable but the right image is right
// there.
func TestDeployerSkipsPullWhenTheDigestIsAlreadyOnTheHost(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "nginx:1.27-alpine", config.Registry{})
	cfg.Builder = nil                  // external image — pull-only
	cfg.PullPolicy = config.PullAlways // the stricter path: tags re-resolved
	proxyDisabled := false
	web := cfg.Servers["web"]
	web.Port = 19088
	web.AppPort = 80
	web.Proxy = &proxyDisabled
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("first deploy: %v\n%s", err, stdout.String())
	}
	// Tag resolution + the rollout pull of the resolved digest.
	first := strings.Count(readIfExists(filepath.Join(env.stateDir, "docker_calls.log")), "pull pull")
	if first != 2 {
		t.Fatalf("want 2 pulls on a cold host, got %d", first)
	}

	stdout.Reset()
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("second deploy: %v\n%s", err, stdout.String())
	}

	// The tag is still resolved against the registry (pull_policy: always, and
	// a tag can move), but the digest pull must be skipped.
	total := strings.Count(readIfExists(filepath.Join(env.stateDir, "docker_calls.log")), "pull pull")
	if got := total - first; got != 1 {
		t.Errorf("want 1 pull on redeploy (tag resolve only), got %d:\n%s", got,
			readIfExists(filepath.Join(env.stateDir, "docker_calls.log")))
	}
	if !strings.Contains(stdout.String(), "already present") {
		t.Errorf("the skip should be reported:\n%s", stdout.String())
	}
}

// pull_policy: missing extends the skip to tags, so a redeploy of an image the
// host already has touches the registry not at all.
func TestDeployerPullPolicyMissingSkipsTheRegistryEntirely(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "nginx:1.27-alpine", config.Registry{})
	cfg.Builder = nil
	cfg.PullPolicy = config.PullMissing
	proxyDisabled := false
	web := cfg.Servers["web"]
	web.Port = 19089
	web.AppPort = 80
	web.Proxy = &proxyDisabled
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("first deploy: %v\n%s", err, stdout.String())
	}
	first := strings.Count(readIfExists(filepath.Join(env.stateDir, "docker_calls.log")), "pull pull")

	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("second deploy: %v\n%s", err, stdout.String())
	}
	total := strings.Count(readIfExists(filepath.Join(env.stateDir, "docker_calls.log")), "pull pull")
	if got := total - first; got != 0 {
		t.Errorf("want no pulls at all on redeploy under pull_policy: missing, got %d", got)
	}
}

// The safety half of the same rule: a moving tag must still be re-resolved
// under the default policy, or a deploy would silently ship a stale image.
func TestDeployerDefaultPolicyStillResolvesTags(t *testing.T) {
	// An unset policy is the default, "missing" — the same answer a loaded
	// config gives, so code paths that build a Config directly do not diverge.
	unset := &config.Config{}
	if !unset.SkipPullIfPresent("nginx:1.27-alpine") {
		t.Error("an unset policy should behave as the default (missing)")
	}

	cfg := &config.Config{PullPolicy: config.PullAlways}
	if cfg.SkipPullIfPresent("nginx:1.27-alpine") {
		t.Error("a tag must not be skipped under pull_policy: always")
	}
	if !cfg.SkipPullIfPresent("nginx@sha256:abc123") {
		t.Error("a digest names exact content; re-pulling it cannot change anything")
	}
	missing := &config.Config{PullPolicy: config.PullMissing}
	if !missing.SkipPullIfPresent("nginx:1.27-alpine") {
		t.Error("pull_policy: missing should skip a present tag")
	}
}

// An accessory is the only way to run a second image beside the app, and many
// images are configured by flags rather than environment — a log store's
// retention, a collector's config path. Without cmd reaching docker run they
// are stuck with the image default.
func TestAccessoryBootPassesCmdToDockerRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if err := deployer.AccessoryBoot(ctx, "redis"); err != nil {
		t.Fatalf("accessory boot: %v", err)
	}

	calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	want := "redis:7 redis-server --save 60 1"
	if !strings.Contains(calls, want) {
		t.Errorf("docker run should carry the accessory cmd after the image; wanted %q in:\n%s", want, calls)
	}
}

// gpus reaches docker run as --gpus, for the app's containers and for
// accessories, with a device list kept in the double quotes docker's CSV
// parsing needs.
func TestGPUsReachDockerRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "nginx:1.27-alpine", config.Registry{})
	cfg.Builder = nil
	proxyDisabled := false
	web := cfg.Servers["web"]
	web.Port = 19085
	web.AppPort = 80
	web.Proxy = &proxyDisabled
	web.GPUs = "all"
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")
	redis := cfg.Accessories["redis"]
	redis.GPUs = "device=0,1"
	cfg.Accessories["redis"] = redis
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("deploy: %v\ndocker calls:\n%s", err, readIfExists(filepath.Join(env.stateDir, "docker_calls.log")))
	}
	if err := deployer.AccessoryBoot(ctx, "redis"); err != nil {
		t.Fatalf("accessory boot: %v", err)
	}
	calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	if !strings.Contains(calls, "--name testapp-web-") || !strings.Contains(calls, "--gpus all") {
		t.Errorf("the app's docker run should carry --gpus all:\n%s", calls)
	}
	if !strings.Contains(calls, `--gpus "device=0,1"`) {
		t.Errorf("the accessory's docker run should carry --gpus \"device=0,1\":\n%s", calls)
	}
}

// A host with no proxy never runs `qifa proxy boot`, which creates the estate
// network every container joins; docker run then failed with "network kamal
// not found". The deploy now creates it before running.
func TestDeployCreatesTheNetworkOnAHostWithoutAProxy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "nginx:1.27-alpine", config.Registry{})
	cfg.Builder = nil
	proxyDisabled := false
	web := cfg.Servers["web"]
	web.Port, web.AppPort, web.Proxy = 19086, 80, &proxyDisabled
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")
	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	create := strings.Index(calls, "network create "+cfg.ProxyBoot.Network)
	run := strings.Index(calls, "run -d --restart unless-stopped --name testapp-web-")
	if create < 0 || run < 0 || create > run {
		t.Errorf("the network should be created before docker run:\n%s", calls)
	}
}

// Where docker runs in a VM (Docker Desktop on macOS), the host has no route
// to container addresses, so the health probe of a proxied container runs in
// a throwaway container on the docker network instead: from the app's own
// image, which the host already has, or from busybox when that image has no
// shell. On Linux it runs on the host as before.
func TestHealthcheckRunsInsideTheNetworkWhereDockerIsInAVM(t *testing.T) {
	for _, tc := range []struct {
		name, os  string
		noShell   bool
		probeWith string // image of the probe container, "" for none
	}{
		{"linux", "Linux", false, ""},
		{"vm", "Darwin", false, "app"},
		{"vm, image without a shell", "Darwin", true, probeImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			env := newIntegrationEnv(t)
			if err := os.WriteFile(filepath.Join(env.stateDir, "uname"), []byte(tc.os+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
			delete(cfg.Servers, "worker")
			store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			deployer, err := New(cfg, store, &stdout, &stderr)
			if err != nil {
				t.Fatal(err)
			}
			if tc.noShell {
				// Every testapp image: the deploy builds and tags it.
				if err := os.WriteFile(filepath.Join(env.stateDir, "no_shell"), []byte("testapp\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := deployer.Deploy(ctx); err != nil {
				t.Fatalf("deploy: %v\ndocker calls:\n%s", err, readIfExists(filepath.Join(env.stateDir, "docker_calls.log")))
			}
			calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
			probeApp := strings.Contains(calls, "run --rm --network kamal --entrypoint sh testapp")
			probeBusybox := strings.Contains(calls, "run --rm --network kamal --entrypoint sh "+probeImage)
			switch tc.probeWith {
			case "":
				if probeApp || probeBusybox {
					t.Errorf("Linux should probe from the host:\n%s", calls)
				}
			case "app":
				if !probeApp || probeBusybox {
					t.Errorf("the probe should use the app's image only:\n%s", calls)
				}
			default:
				if !probeApp || !probeBusybox {
					t.Errorf("the probe should try the app's image, then busybox:\n%s", calls)
				}
			}
			if got, want := strings.Contains(calls, "pull "+probeImage), tc.probeWith == probeImage; got != want {
				t.Errorf("busybox pulled = %v, want %v:\n%s", got, want, calls)
			}
			if curl := readIfExists(filepath.Join(env.stateDir, "curl_calls.log")); !strings.Contains(curl, "http://172.18.0.") {
				t.Errorf("the probe should reach the container's address:\n%s", curl)
			}
		})
	}
}

// A config with a proxy: host needs no `qifa proxy boot` and no proxy_boot
// block: the deploy boots kamal-proxy on the proxied host where it is
// missing, then routes to the app through it.
func TestDeployBootsAMissingProxy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	cfg.ProxyBoot.Hosts = nil
	delete(cfg.Servers, "worker")
	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("deploy: %v\ndocker calls:\n%s", err, readIfExists(filepath.Join(env.stateDir, "docker_calls.log")))
	}
	calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	boot := strings.Index(calls, "--name kamal-proxy")
	app := strings.Index(calls, "--name testapp-web-")
	if boot < 0 || app < 0 || boot > app {
		t.Errorf("kamal-proxy should be booted before the app container runs:\n%s", calls)
	}
	if !strings.Contains(stderr.String()+stdout.String(), "kamal-proxy is not running") {
		t.Errorf("the deploy should say it is booting the proxy:\n%s%s", stdout.String(), stderr.String())
	}
	if proxyCalls := readIfExists(filepath.Join(env.stateDir, "proxy_calls.log")); !strings.Contains(proxyCalls, "deploy testapp") {
		t.Errorf("the app was not routed through the booted proxy:\n%s", proxyCalls)
	}

	// The second deploy finds it running and boots nothing.
	if err := os.Truncate(filepath.Join(env.stateDir, "docker_calls.log"), 0); err != nil {
		t.Fatal(err)
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	if calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log")); strings.Contains(calls, "--name kamal-proxy") {
		t.Errorf("a running proxy was booted again:\n%s", calls)
	}
}

// A role proxied only by being called "web", with no proxy: host, never
// asked for routing: the deploy must not take ports 80 and 443 for it, and
// still says to boot the proxy.
func TestDeployDoesNotBootAProxyNobodyAskedFor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	cfg.ProxyBoot.Hosts = nil
	cfg.Proxy.Host = ""
	delete(cfg.Servers, "worker")
	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	err = deployer.Deploy(ctx)
	if err == nil || !strings.Contains(err.Error(), "qifa proxy boot") {
		t.Fatalf("deploy should fail pointing at qifa proxy boot: %v", err)
	}
	if calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log")); strings.Contains(calls, "--name kamal-proxy") {
		t.Errorf("a proxy was booted for a config with no proxy: host:\n%s", calls)
	}
}

// With no proxy_boot.hosts, `qifa proxy boot` boots on the proxied roles'
// hosts.
func TestProxyBootDefaultsToTheProxiedHosts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	cfg.ProxyBoot.Hosts = nil
	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.ProxyBoot(ctx); err != nil {
		t.Fatalf("proxy boot: %v", err)
	}
	if calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log")); !strings.Contains(calls, "--name kamal-proxy") {
		t.Errorf("proxy boot did not boot on the web role's host:\n%s", calls)
	}
}

// networks: joins Compose-owned networks besides the estate one. The
// container is created, connected (with the role's alias on each network) and
// only then started, so the app never runs without the network it reaches its
// database through.
func TestDeployJoinsExtraNetworks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	env := newIntegrationEnv(t)
	if err := os.MkdirAll(filepath.Join(env.stateDir, "networks"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"shop_default", "shop_backend"} {
		if err := os.WriteFile(filepath.Join(env.stateDir, "networks", n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "nginx:1.27-alpine", config.Registry{})
	cfg.Builder = nil
	proxyDisabled := false
	web := cfg.Servers["web"]
	web.Port, web.AppPort, web.Proxy = 19087, 80, &proxyDisabled
	web.Networks = []string{"shop_default"}
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")
	redis := cfg.Accessories["redis"]
	redis.Networks = []string{"shop_backend"}
	cfg.Accessories["redis"] = redis
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("deploy: %v\ndocker calls:\n%s", err, readIfExists(filepath.Join(env.stateDir, "docker_calls.log")))
	}
	if err := deployer.AccessoryBoot(ctx, "redis"); err != nil {
		t.Fatalf("accessory boot: %v", err)
	}
	calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	create := strings.Index(calls, "create --restart unless-stopped --name testapp-web-")
	connect := strings.Index(calls, "network connect --alias testapp-web shop_default testapp-web-")
	start := strings.Index(calls, "start start testapp-web-")
	if create < 0 || connect < 0 || start < 0 || !(create < connect && connect < start) {
		t.Errorf("the app should be created, connected with its alias, then started:\n%s", calls)
	}
	if !strings.Contains(calls, "network connect shop_backend testapp-accessory-redis") {
		t.Errorf("the accessory should join its network, with no alias:\n%s", calls)
	}
	if strings.Contains(calls, "network create shop_") {
		t.Errorf("qifa must not create networks it joins but does not own:\n%s", calls)
	}
}

// A missing joined network fails the deploy before the running container is
// touched: a non-proxied role stops its old container before starting the new
// one, and discovering the missing network at that point would leave it down.
func TestDeployRefusesAMissingNetworkBeforeStopping(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "nginx:1.27-alpine", config.Registry{})
	cfg.Builder = nil
	proxyDisabled := false
	web := cfg.Servers["web"]
	web.Port, web.AppPort, web.Proxy = 19088, 80, &proxyDisabled
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")
	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("first deploy: %v", err)
	}

	web.Networks = []string{"shop_default"}
	cfg.Servers["web"] = web
	deployer, err = New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	before := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	err = deployer.Deploy(ctx)
	if err == nil || !strings.Contains(err.Error(), "shop_default") || !strings.Contains(err.Error(), "docker compose up") {
		t.Fatalf("deploy should fail naming the missing network: %v", err)
	}
	after := strings.TrimPrefix(readIfExists(filepath.Join(env.stateDir, "docker_calls.log")), before)
	if strings.Contains(after, "stop ") || strings.Contains(after, "rm ") {
		t.Errorf("the running container was touched before the network check:\n%s", after)
	}
}

// Accessory env is plaintext in the config, so a database password has to come
// from somewhere else. secret_command output reaches the accessory's env file,
// merged over env.
func TestAccessoryBootMergesSecretCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	redis := cfg.Accessories["redis"]
	redis.Env = map[string]string{"MODE": "cache", "REDIS_PASSWORD": "from-env"}
	redis.SecretCommand = "printf 'REDIS_PASSWORD=from-secret\\n'"
	cfg.Accessories["redis"] = redis

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if err := deployer.AccessoryBoot(ctx, "redis"); err != nil {
		t.Fatalf("accessory boot: %v", err)
	}

	container := readIfExists(filepath.Join(env.stateDir, "containers", "testapp-accessory-redis"))
	var envFile string
	for _, line := range strings.Split(container, "\n") {
		if v, ok := strings.CutPrefix(line, "envfile="); ok {
			envFile = v
		}
	}
	if envFile == "" {
		t.Fatalf("docker run got no --env-file:\n%s", container)
	}
	got := readIfExists(envFile)
	if got != "MODE=cache\nREDIS_PASSWORD=from-secret\n" {
		t.Fatalf("accessory env file = %q, want env merged with secret_command output", got)
	}
}

// An accessory that mounts a file from files: must find a file there. Docker
// creates a missing bind-mount source as a directory, so booting before the
// sync leaves a directory where a config belongs and the container crash-loops
// on "Is a directory" — which says nothing about the missing sync.
func TestAccessoryBootSyncsFilesFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})

	src := filepath.Join(env.root, "accessory.conf")
	if err := os.WriteFile(src, []byte("listen = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(env.root, "delivered", "accessory.conf")
	cfg.Files = []config.FileMapping{{Src: src, Dest: dest}}

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if err := deployer.AccessoryBoot(ctx, "redis"); err != nil {
		t.Fatalf("accessory boot: %v", err)
	}

	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("files: entry was not delivered before the accessory booted: %v", err)
	}
	if string(got) != "listen = 1\n" {
		t.Fatalf("delivered content is %q", got)
	}
}

func TestDeployerRollbackToExplicitVersion(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	proxyDisabled := false
	web := cfg.Servers["web"]
	web.Port = 19087
	web.AppPort = 80
	web.Proxy = &proxyDisabled
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	time.Sleep(1100 * time.Millisecond) // ensure resolveVersion timestamp differs
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("third deploy: %v", err)
	}

	deployments, _, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	versions := []string{}
	for _, d := range deployments {
		if d.Status == state.StatusSucceeded {
			versions = append(versions, d.Version)
		}
	}
	if len(versions) < 3 {
		t.Fatalf("expected 3 successful deploys, got %d (%v)", len(versions), versions)
	}
	target := versions[0] // oldest

	if err := deployer.Rollback(ctx, target); err != nil {
		t.Fatalf("rollback to %q: %v", target, err)
	}
	if err := deployer.Rollback(ctx, "does-not-exist"); err == nil {
		t.Fatal("expected error rolling back to nonexistent version")
	}
}

func TestSweepStaleContainersRemovesOrphanRunning(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	proxyDisabled := false
	web := cfg.Servers["web"]
	web.Port = 19088
	web.AppPort = 80
	web.Proxy = &proxyDisabled
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("first deploy: %v", err)
	}

	// Forge an orphan: write a second running labeled container directly into
	// the fake's container store with a NEWER created timestamp so sweep treats
	// the legitimate one as the orphan when both are running. Easier: use an
	// older timestamp so the legitimate active stays first and the forged one
	// is the orphan.
	containerDir := filepath.Join(env.stateDir, "containers")
	orphanPath := filepath.Join(containerDir, "testapp-web-orphan")
	orphan := "image=testapp:orphan\nenvfile=\ncmd=\nip=172.18.0.99\nstate=running\ncreated=2026-04-25 09:00:00 +0000 UTC\nlabel.qifa.role=web\nlabel.qifa.service=testapp\nlabel.qifa.version=orphan\n"
	if err := os.WriteFile(orphanPath, []byte(orphan), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := deployer.SweepStaleContainers(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}

	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("expected orphan container file removed, stat err = %v", err)
	}
	// The legitimate active should remain.
	entries, _ := os.ReadDir(containerDir)
	if len(entries) != 1 {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected exactly one container after sweep, got %v", names)
	}
}

func TestDeployerMultiPlatformUsesBuildxPush(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, "", "local", "registry.example.com/testapp", config.Registry{
		Server: "registry.example.com", Username: "reg", PasswordEnv: "REGISTRY_PASSWORD",
	})
	cfg.Builder.Platform = "linux/amd64,linux/arm64"
	delete(cfg.Servers, "worker")

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.ProxyBoot(ctx); err != nil {
		t.Fatalf("proxy boot: %v", err)
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	if !strings.Contains(calls, "buildx buildx build --platform linux/amd64,linux/arm64 --push") {
		t.Fatalf("expected buildx --push call, got %q", calls)
	}
	if strings.Contains(calls, "build build -f") {
		t.Fatalf("multi-platform deploy should not use plain docker build, got %q", calls)
	}
	if strings.Contains(calls, "push push") {
		t.Fatalf("multi-platform deploy should not use plain docker push (buildx --push handles it), got %q", calls)
	}
}

func TestDeployerNonProxyHealthCheckUsesPublishedPort(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	server := cfg.Servers["web"]
	proxyEnabled := false
	server.Proxy = &proxyEnabled
	server.Port = 19080
	server.AppPort = 80
	cfg.Servers["web"] = server

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf(
			"deploy failed: %v\nstdout:\n%s\nstderr:\n%s\ndocker calls:\n%s\ncurl calls:\n%s\nproxy calls:\n%s\nsshd log:\n%s",
			err,
			stdout.String(),
			stderr.String(),
			readIfExists(filepath.Join(env.stateDir, "docker_calls.log")),
			readIfExists(filepath.Join(env.stateDir, "curl_calls.log")),
			readIfExists(filepath.Join(env.stateDir, "proxy_calls.log")),
			readIfExists(filepath.Join(env.root, "sshd.log")),
		)
	}

	curlCalls := readIfExists(filepath.Join(env.stateDir, "curl_calls.log"))
	if !strings.Contains(curlCalls, "http://127.0.0.1:19080/up") {
		t.Fatalf("expected health check on published port, got %q", curlCalls)
	}
	if strings.Contains(curlCalls, "http://127.0.0.1:80/up") || strings.Contains(curlCalls, fmt.Sprintf("http://127.0.0.1:%d:19080/up", env.port)) {
		t.Fatalf("unexpected health check on container port, got %q", curlCalls)
	}

	proxyCalls := readIfExists(filepath.Join(env.stateDir, "proxy_calls.log"))
	if strings.Contains(proxyCalls, "deploy") {
		t.Fatalf("expected proxy deploy to be skipped, got %q", proxyCalls)
	}
}

func TestDeployerNonProxyRedeployReplacesActiveContainer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	server := cfg.Servers["web"]
	proxyEnabled := false
	server.Proxy = &proxyEnabled
	server.Port = 19080
	server.AppPort = 80
	cfg.Servers["web"] = server

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("first deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf(
			"second deploy failed: %v\nstdout:\n%s\nstderr:\n%s\ndocker calls:\n%s\nsshd log:\n%s",
			err,
			stdout.String(),
			stderr.String(),
			readIfExists(filepath.Join(env.stateDir, "docker_calls.log")),
			readIfExists(filepath.Join(env.root, "sshd.log")),
		)
	}

	dockerCalls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	if !strings.Contains(dockerCalls, "stop testapp-web-") {
		t.Fatalf("expected previous non-proxy container stop before redeploy, got %q", dockerCalls)
	}
}

// A role that opts out of the proxy is still on the estate's docker network,
// and still answers to a name that survives a version bump. Without both, an
// internal-only service — no hostname, no published port — could neither reach
// its accessories nor be reached by its peers.
func TestDeployerNonProxyRoleJoinsNetworkWithServiceAlias(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	server := cfg.Servers["web"]
	proxyEnabled := false
	server.Proxy = &proxyEnabled
	server.AppPort = 80
	// No Port: nothing published on the host, which is the whole point.
	server.Port = 0
	cfg.Servers["web"] = server

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("deploy failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}

	dockerCalls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	for _, want := range []string{
		"--network kamal",
		"--network-alias testapp-web",
	} {
		if !strings.Contains(dockerCalls, want) {
			t.Fatalf("expected %q in docker calls, got %q", want, dockerCalls)
		}
	}
	// The proxy is never told about it: no hostname, no route.
	if calls := readIfExists(filepath.Join(env.stateDir, "proxy_calls.log")); strings.Contains(calls, "deploy") {
		t.Fatalf("non-proxied role registered a proxy route: %q", calls)
	}

	// A second deploy has to stop the previous container before starting the
	// new one, or both would answer to the alias and docker would round-robin
	// between two versions. With no published port, saying so in terms of a
	// port would name a reason that does not exist here.
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("second deploy failed: %v\nstderr:\n%s", err, stderr.String())
	}
	if out := stdout.String(); !strings.Contains(out, "it holds the service alias") {
		t.Fatalf("expected the alias to be given as the reason for stopping first, got:\n%s", out)
	}
}

// Deploying to the machine qifa runs on should not require sshd, a key, or a
// known_hosts entry. The ssh.key here points at a file that does not exist, so
// the deploy can only pass if nothing ever opens an SSH connection.
func TestDeployerLocalTransportNeedsNoSSH(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	cfg.SSH = config.SSH{User: "nobody", Key: filepath.Join(env.root, "definitely-not-a-key")}

	proxyDisabled := false
	web := cfg.Servers["web"]
	web.Hosts = []string{sshpkg.LocalHost}
	web.Port = 19081
	web.AppPort = 80
	web.Proxy = &proxyDisabled
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")
	cfg.ProxyBoot.Hosts = []string{sshpkg.LocalHost}
	cfg.Accessories = nil

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("local deploy failed: %v\nstdout:\n%s\ndocker calls:\n%s", err, stdout.String(),
			readIfExists(filepath.Join(env.stateDir, "docker_calls.log")))
	}

	calls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	if !strings.Contains(calls, "build build") {
		t.Errorf("expected a local build, got:\n%s", calls)
	}
	if !strings.Contains(calls, "run -d --restart unless-stopped --name testapp-web-") {
		t.Errorf("expected the container to be started, got:\n%s", calls)
	}

	deployments, _, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(deployments) == 0 || deployments[len(deployments)-1].Status != state.StatusSucceeded {
		t.Fatalf("expected a succeeded deployment, got %+v", deployments)
	}
}

// A failure on the local transport must be explained the same way a remote one
// is — the whole point of the transport is that it changes nothing else.
func TestDeployerLocalTransportDiagnosesFailedPull(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Setenv("QIFA_PULL_RETRIES", "0")

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "registry", "registry.example.com/testapp:v1", config.Registry{})
	cfg.Builder = nil // external image — pull-only
	web := cfg.Servers["web"]
	web.Hosts = []string{sshpkg.LocalHost}
	cfg.Servers["web"] = web
	delete(cfg.Servers, "worker")
	cfg.ProxyBoot.Hosts = []string{sshpkg.LocalHost}

	if err := os.WriteFile(filepath.Join(env.stateDir, "fail_pull"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}

	err = deployer.Deploy(ctx)
	if err == nil {
		t.Fatal("expected the deploy to fail")
	}
	for _, want := range []string{"cannot resolve the registry hostname", "what to check:", "host diagnostics (local)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("local failure is missing %q:\n%s", want, err.Error())
		}
	}
}

type integrationEnv struct {
	root       string
	home       string
	stateDir   string
	fakeBin    string
	buildDir   string
	repoDir    string
	port       int
	sshdConfig string
}

func newIntegrationEnv(t *testing.T) *integrationEnv {
	t.Helper()

	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(root, "state")
	fakeBin := filepath.Join(root, "fakebin")
	buildDir := filepath.Join(root, "buildctx")
	repoDir := filepath.Join(root, "repo-src")
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{stateDir, fakeBin, buildDir, repoDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("HOME", home)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REGISTRY_PASSWORD", "secret")
	t.Setenv("DATABASE_URL", "postgres://db/test")

	env := &integrationEnv{
		root:     root,
		home:     home,
		stateDir: stateDir,
		fakeBin:  fakeBin,
		buildDir: buildDir,
		repoDir:  repoDir,
		port:     freePort(t),
	}

	env.writeBuildContext(t)
	env.writeGitRepo(t)
	env.writeFakeExecutables(t)
	env.generateKeys(t)
	env.startSSHD(t)

	return env
}

func (e *integrationEnv) config(t *testing.T, host, source, image string, registryCfg config.Registry) *config.Config {
	t.Helper()
	host = strings.ReplaceAll(host, "%PORT%", fmt.Sprintf("%d", e.port))

	builder := &config.Builder{
		Host:       host,
		Dockerfile: "Dockerfile",
		Platform:   "linux/amd64",
	}
	if source == "git" {
		builder.Repo = e.repoDir
		builder.Ref = "main"
		builder.Subdir = "."
	} else {
		builder.Context = e.buildDir
	}

	return &config.Config{
		Service: "testapp",
		Image:   image,
		Servers: map[string]config.Server{
			"web": {
				Hosts: []string{fmt.Sprintf("127.0.0.1:%d", e.port)},
				Port:  3000,
			},
			"worker": {
				Hosts: []string{fmt.Sprintf("127.0.0.1:%d", e.port)},
				Cmd:   config.Command{Shell: "./worker"},
			},
		},
		Proxy: config.Proxy{
			Host:    "app.example.test",
			AppPort: 3000,
			Healthcheck: config.Healthcheck{
				Path:     "/up",
				Interval: 10 * time.Millisecond,
				Timeout:  time.Second,
			},
		},
		ProxyBoot: config.ProxyBoot{
			Hosts:   []string{fmt.Sprintf("127.0.0.1:%d", e.port)},
			Network: "kamal",
		},
		Registry: registryCfg,
		Env: config.Env{
			Clear: map[string]string{
				"APP_ENV": "production",
			},
			Secret: []string{"DATABASE_URL"},
		},
		Builder: builder,
		SSH: config.SSH{
			User: currentUsername(t),
			Key:  "~/id_ed25519",
		},
		Hooks: config.Hooks{
			PreBuild:    filepath.Join(e.root, "pre_build.sh"),
			PostDeploy:  filepath.Join(e.root, "post_deploy.sh"),
			PreRollback: filepath.Join(e.root, "pre_rollback.sh"),
		},
		Accessories: map[string]config.Accessory{
			"redis": {
				Image: "redis:7",
				Host:  fmt.Sprintf("127.0.0.1:%d", e.port),
				Cmd:   "redis-server --save 60 1",
			},
		},
	}
}

func (e *integrationEnv) writeBuildContext(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.buildDir, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.buildDir, "app.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *integrationEnv) writeGitRepo(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.repoDir, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.repoDir, "app.txt"), []byte("hello from git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *integrationEnv) writeFakeExecutables(t *testing.T) {
	t.Helper()

	writeExecutable(t, filepath.Join(e.fakeBin, "docker"), fmt.Sprintf(`#!/bin/sh
set -eu
state=%q
mkdir -p "$state/containers"
echo "$1 $*" >> "$state/docker_calls.log"
cmd="$1"
shift
case "$cmd" in
  pull)
    # Tests create $state/fail_pull to simulate a host that cannot reach the
    # registry; the message is verbatim Docker output for a DNS failure.
    if [ -f "$state/fail_pull" ]; then
      echo 'Error response from daemon: Get "https://registry.example.com/v2/": dial tcp: lookup registry.example.com on 10.0.0.2:53: no such host' >&2
      exit 1
    fi
    # Record what is now local, so docker image inspect can answer honestly
    # and the pull-skipping policy is actually exercised.
    printf '%%s\n' "$1" >> "$state/images.txt"
    exit 0
    ;;
  image)
    # docker image inspect <ref>: present only if a pull recorded it.
    if [ "${1:-}" = "inspect" ]; then
      shift
      if grep -qxF "$1" "$state/images.txt" 2>/dev/null; then exit 0; fi
      echo "Error: No such image: $1" >&2
      exit 1
    fi
    echo "unsupported docker image command: $*" >&2
    exit 1
    ;;
  build|push|info|login|buildx)
    exit 0
    ;;
  network)
    if [ "${1:-}" = "create" ] || [ "${1:-}" = "connect" ]; then
      exit 0
    fi
    # Networks another tool owns exist when a test creates
    # $state/networks/<name>.
    if [ "${1:-}" = "inspect" ]; then
      [ -f "$state/networks/$2" ] && exit 0
      echo "Error response from daemon: network $2 not found" >&2
      exit 1
    fi
    echo "unsupported docker network command: $*" >&2
    exit 1
    ;;
  ps)
    name_filters=""
    label_filters=""
    format=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        -a) shift ;;
        --filter)
          case "$2" in
            name=^*) name_filters="$name_filters ${2#name=^}" ;;
            label=*) label_filters="$label_filters ${2#label=}" ;;
          esac
          shift 2
          ;;
        --format) format="$2"; shift 2 ;;
        *) shift ;;
      esac
    done
    for path in "$state"/containers/*; do
      [ -e "$path" ] || continue
      name="$(basename "$path")"
      match=1
      for nf in $name_filters; do
        case "$name" in "$nf"*) ;; *) match=0 ;; esac
      done
      for lf in $label_filters; do
        key="${lf%%=*}"
        val="${lf#*=}"
        if ! grep -qx "label.${key}=${val}" "$path"; then match=0; fi
      done
      [ "$match" = 1 ] || continue
      case "$format" in
        ""|"{{.Names}}")
          printf '%%s\n' "$name"
          ;;
        *)
          version="$(awk -F= '/^label.qifa.version=/{print $2}' "$path")"
          state_val="$(awk -F= '/^state=/{print $2}' "$path")"
          created="$(awk -F= '/^created=/{print $2}' "$path")"
          image="$(awk -F= '/^image=/{print $2}' "$path")"
          printf '%%s\037%%s\037%%s\037%%s\037%%s\n' "$name" "$version" "$state_val" "$created" "$image"
          ;;
      esac
    done
    ;;
  run|create)
    # docker run --rm --network <net> --entrypoint sh <image> -c <cmd>: the
    # health probe on a host whose docker runs in a VM. Run the probe here,
    # against the fake curl, as the throwaway container would — unless a
    # test listed a prefix of the image in $state/no_shell, where docker
    # exits 127.
    if [ "${1:-}" = "--rm" ]; then
      img=""
      while [ "$#" -gt 0 ] && [ "$1" != "-c" ]; do img="$1"; shift; done
      if [ -f "$state/no_shell" ]; then
        while read -r prefix; do
          case "$img" in "$prefix"*)
            echo 'docker: Error response from daemon: exec: "sh": executable file not found in $PATH' >&2
            exit 127 ;;
          esac
        done < "$state/no_shell"
      fi
      /bin/sh -c "$2"
      exit $?
    fi
    initial=running
    if [ "$cmd" = "create" ]; then initial=created; fi
    name=""
    envfile=""
    image=""
    usercmd=""
    labels=""
    count=$(find "$state/containers" -maxdepth 1 -type f 2>/dev/null | wc -l)
    ipoctet=$((count + 10))
    seq=$((count + 1))
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --restart|--name|--env-file|-p|--network|--network-alias|--volume|--log-driver|--log-opt|--gpus)
          key="$1"; val="$2"
          if [ "$key" = "--name" ]; then name="$val"; fi
          if [ "$key" = "--env-file" ]; then envfile="$val"; fi
          shift 2
          ;;
        --label) labels="$labels $2"; shift 2 ;;
        -d|--privileged) shift ;;
        *)
          image="$1"; shift; usercmd="$*"; break
          ;;
      esac
    done
    file="$state/containers/$name"
    {
      printf 'image=%%s\n' "$image"
      printf 'envfile=%%s\n' "$envfile"
      printf 'cmd=%%s\n' "$usercmd"
      printf 'ip=172.18.0.%%s\n' "$ipoctet"
      printf 'state=%%s\n' "$initial"
      printf 'created=2026-04-25 10:00:%%02d +0000 UTC\n' "$seq"
      for l in $labels; do
        printf 'label.%%s\n' "$l"
      done
    } > "$file"
    ;;
  inspect)
    fmt=""
    if [ "${1:-}" = "-f" ] || [ "${1:-}" = "--format" ]; then
      fmt="$2"
      shift 2
    fi
    name="$1"
    case "$fmt" in
      *State.FinishedAt*)
        for n in "$@"; do
          f="$(awk -F= '/^finished=/{print $2}' "$state/containers/$n" 2>/dev/null)"
          printf '%%s /%%s\n' "${f:-0001-01-01T00:00:00Z}" "$n"
        done
        ;;
      *State.Status*)
        # As docker does: a missing container is an error, not empty output.
        if [ ! -f "$state/containers/$name" ]; then
          echo "Error: No such object: $name" >&2
          exit 1
        fi
        st="$(awk -F= '/^state=/{print $2}' "$state/containers/$name")"
        printf '%%s exit=0 error=\n' "$st"
        ;;
      *RepoDigests*)
        # shasum is the portable spelling; macOS has no sha256sum by default.
        digest="$(printf '%%s' "$name" | { sha256sum 2>/dev/null || shasum -a 256; } | cut -c1-64)"
        printf '%%s@sha256:%%s\n' "$name" "$digest"
        ;;
      *)
        if [ -f "$state/containers/$name" ]; then
          awk -F= '/^ip=/{print $2}' "$state/containers/$name"
        fi
        ;;
    esac
    ;;
  logs)
    if [ "${1:-}" = "--tail" ]; then shift 2; fi
    cat "$state/containers/$1"
    ;;
  exec)
    name="$1"
    shift
    if [ "$name" = "kamal-proxy" ] && [ "${1:-}" = "kamal-proxy" ]; then
      echo "$*" >> "$state/proxy_calls.log"
      # list --json answers with the last route deployed, as the real
      # proxy would, so reconcile can compare it with the containers.
      if [ "${2:-}" = "list" ] && [ "${3:-}" = "--json" ]; then
        last="$(grep '^kamal-proxy deploy ' "$state/proxy_calls.log" | tail -1 || true)"
        svc="$(printf '%%s' "$last" | awk '{print $3}')"
        target="$(printf '%%s' "$last" | sed -n 's/.*--target \([^ ]*\).*/\1/p')"
        if [ -n "$svc" ]; then
          printf '{"%%s": {"hosts": ["app.example.test"], "path_prefixes": ["/"], "tls": false, "targets": ["%%s"], "read_targets": [], "state": "running"}}\n' "$svc" "$target"
        else
          echo '{}'
        fi
      fi
      exit 0
    fi
    if [ "$1" = "sh" ] && [ "$2" = "-lc" ]; then
      shift 2
      /bin/sh -c "$1"
      exit 0
    fi
    echo "unsupported exec invocation for $name" >&2
    exit 1
    ;;
  stop)
    name="$1"
    file="$state/containers/$name"
    if [ -f "$file" ]; then
      # Not sed -i: BSD sed (macOS) reads the next argument as a backup
      # suffix, so the edit silently fails and the container stays "running"
      # — which the next deploy sweep then removes as an orphan.
      sed 's/^state=.*/state=exited/' "$file" > "$file.tmp" && mv "$file.tmp" "$file"
      # When it stopped, as docker records it (.State.FinishedAt): a
      # counter keeps successive stops in order.
      n=$(( $(cat "$state/stop_seq" 2>/dev/null || echo 0) + 1 ))
      echo "$n" > "$state/stop_seq"
      grep -v '^finished=' "$file" > "$file.tmp"; mv "$file.tmp" "$file"
      printf 'finished=2026-04-25T11:%%02d:%%02dZ\n' $((n / 60)) $((n %% 60)) >> "$file"
    fi
    ;;
  start)
    file="$state/containers/$1"
    if [ -f "$file" ]; then
      sed 's/^state=.*/state=running/' "$file" > "$file.tmp" && mv "$file.tmp" "$file"
    fi
    ;;
  rm)
    if [ "${1:-}" = "-f" ]; then shift; fi
    rm -f "$state/containers/$1"
    ;;
  *)
    echo "unsupported docker command: $cmd" >&2
    exit 1
    ;;
esac
`, e.stateDir))

	// uname answers Linux, where docker runs on the host, unless a test
	// writes another OS to $state/uname to stand for Docker Desktop.
	writeExecutable(t, filepath.Join(e.fakeBin, "uname"), fmt.Sprintf(`#!/bin/sh
if [ -f %[1]q/uname ]; then cat %[1]q/uname; else echo Linux; fi
`, e.stateDir))

	writeExecutable(t, filepath.Join(e.fakeBin, "kamal-proxy"), fmt.Sprintf(`#!/bin/sh
set -eu
echo "$*" >> %q/proxy_calls.log
if [ "${1:-}" = "--version" ]; then
  echo "kamal-proxy 0.0.0"
  exit 0
fi
if [ "${1:-}" = "run" ]; then
  : > /tmp/kamal-proxy.sock
fi
`, e.stateDir))

	writeExecutable(t, filepath.Join(e.fakeBin, "curl"), fmt.Sprintf(`#!/bin/sh
set -eu
echo "$*" >> %q/curl_calls.log
echo ok
`, e.stateDir))

	writeExecutable(t, filepath.Join(e.fakeBin, "git"), fmt.Sprintf(`#!/bin/sh
set -eu
state=%q
echo "$*" >> "$state/git_calls.log"
cmd="$1"
shift
case "$cmd" in
  clone)
    # Skip any flags qifa passes (e.g. --progress); the positional args are
    # the source and destination.
    while [ "$#" -gt 0 ]; do
      case "$1" in
        -*) shift ;;
        *) break ;;
      esac
    done
    src="$1"
    dst="$2"
    mkdir -p "$dst"
    cp -R "$src"/. "$dst"/
    ;;
  -C)
    repo="$1"
    shift
    subcmd="$1"
    shift
    case "$subcmd" in
      checkout)
        printf 'ref=%%s\n' "$1" > "$repo/.git-checkout"
        ;;
      *)
        echo "unsupported git subcommand: $subcmd" >&2
        exit 1
        ;;
    esac
    ;;
  *)
    echo "unsupported git command: $cmd" >&2
    exit 1
    ;;
esac
`, e.stateDir))

	for _, hook := range []string{"pre_build", "post_deploy", "pre_rollback"} {
		writeExecutable(t, filepath.Join(e.root, hook+".sh"), fmt.Sprintf(`#!/bin/sh
set -eu
echo %s >> %q/hook_calls.log
`, hook, e.stateDir))
	}

	writeExecutable(t, filepath.Join(e.root, "remote-shell"), fmt.Sprintf(`#!/bin/sh
set -eu
export PATH=%q:"$PATH"
export FAKE_STATE_DIR=%q
if [ -n "${SSH_ORIGINAL_COMMAND:-}" ]; then
  exec /bin/sh -c "$SSH_ORIGINAL_COMMAND"
fi
exec /bin/sh
`, e.fakeBin, e.stateDir))
}

func (e *integrationEnv) generateKeys(t *testing.T) {
	t.Helper()

	clientKey := filepath.Join(e.home, "id_ed25519")
	hostKey := filepath.Join(e.root, "ssh_host_ed25519_key")

	runCmd(t, exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", clientKey))
	runCmd(t, exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", hostKey))

	pubKey, err := os.ReadFile(clientKey + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.root, "authorized_keys"), pubKey, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *integrationEnv) startSSHD(t *testing.T) {
	t.Helper()

	configPath := filepath.Join(e.root, "sshd_config")
	e.sshdConfig = configPath
	sshdLog := filepath.Join(e.root, "sshd.log")
	configText := fmt.Sprintf(`Port %d
ListenAddress 127.0.0.1
HostKey %s
AuthorizedKeysFile %s
PidFile %s
PasswordAuthentication no
KbdInteractiveAuthentication no
ChallengeResponseAuthentication no
PubkeyAuthentication yes
PermitRootLogin no
AllowUsers %s
UsePAM no
StrictModes no
LogLevel VERBOSE
PrintMotd no
ForceCommand %s
`, e.port, filepath.Join(e.root, "ssh_host_ed25519_key"), filepath.Join(e.root, "authorized_keys"), filepath.Join(e.root, "sshd.pid"), currentUsername(t), filepath.Join(e.root, "remote-shell"))
	if err := os.WriteFile(configPath, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}

	sshdPath, err := exec.LookPath("sshd")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sshdPath, "-D", "-f", configPath, "-E", sshdLog)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	waitForTCP(t, e.port, sshdLog)

	knownHosts := filepath.Join(e.home, ".ssh", "known_hosts")
	keyscan := exec.Command("ssh-keyscan", "-p", fmt.Sprintf("%d", e.port), "127.0.0.1")
	output, err := keyscan.Output()
	if err != nil {
		logData, _ := os.ReadFile(sshdLog)
		t.Fatalf("ssh-keyscan failed: %v\nsshd log:\n%s", err, string(logData))
	}
	if err := os.WriteFile(knownHosts, output, 0o600); err != nil {
		t.Fatal(err)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func waitForTCP(t *testing.T, port int, logPath string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	logData, _ := os.ReadFile(logPath)
	t.Fatalf("sshd did not start on port %d\nsshd log:\n%s", port, string(logData))
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func runCmd(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%q failed: %v\n%s", strings.Join(cmd.Args, " "), err, string(output))
	}
}

func currentUsername(t *testing.T) string {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return u.Username
}

func readIfExists(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

func TestReregisterProxyRedeploysRoutesWithoutStartingContainers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.ProxyBoot(ctx); err != nil {
		t.Fatalf("proxy boot failed: %v", err)
	}
	if err := deployer.Deploy(ctx); err != nil {
		t.Fatalf("deploy failed: %v\ndocker calls:\n%s", err, readIfExists(filepath.Join(env.stateDir, "docker_calls.log")))
	}
	for _, log := range []string{"docker_calls.log", "proxy_calls.log"} {
		if err := os.Truncate(filepath.Join(env.stateDir, log), 0); err != nil {
			t.Fatal(err)
		}
	}

	n, err := deployer.ReregisterProxy(ctx)
	if err != nil {
		t.Fatalf("ReregisterProxy: %v\nstderr:\n%s", err, stderr.String())
	}
	if n != 1 {
		t.Fatalf("re-registered %d routes, want 1 (the proxied web role only)", n)
	}
	if proxyCalls := readIfExists(filepath.Join(env.stateDir, "proxy_calls.log")); !strings.Contains(proxyCalls, "deploy") {
		t.Fatalf("expected a kamal-proxy deploy, got %q", proxyCalls)
	}
	dockerCalls := readIfExists(filepath.Join(env.stateDir, "docker_calls.log"))
	for _, rejected := range []string{"run ", "start ", "stop ", "restart "} {
		if strings.Contains(dockerCalls, rejected) {
			t.Fatalf("re-registering must not touch containers, got docker call %q in %q", rejected, dockerCalls)
		}
	}
}

// Redeploying the live version on a proxied role must not leave the proxy
// without a container: the replacement starts beside the old one under the
// alternate name, the proxy switches to it, and only then does the old one
// go. The next redeploy of that version alternates back.
func TestDeployerSameVersionRedeployOverlapsOnProxiedRole(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "testapp", config.Registry{})
	delete(cfg.Servers, "worker")
	cfg.Accessories = nil
	server := cfg.Servers["web"]
	server.Port = 0 // proxied: nothing published, nothing contested
	cfg.Servers["web"] = server

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	deployer.PinVersion("v1", false)
	if err := deployer.ProxyBoot(ctx); err != nil {
		t.Fatalf("proxy boot: %v", err)
	}

	callsLog := filepath.Join(env.stateDir, "docker_calls.log")
	containers := filepath.Join(env.stateDir, "containers")
	deploy := func(n int) []string {
		t.Helper()
		_ = os.Remove(callsLog)
		if err := deployer.Deploy(ctx); err != nil {
			t.Fatalf("deploy %d failed: %v\nstdout:\n%s\nstderr:\n%s\ndocker calls:\n%s", n, err, stdout.String(), stderr.String(), readIfExists(callsLog))
		}
		return strings.Split(readIfExists(callsLog), "\n")
	}
	// index of the first call matching verb and ending in exactly name.
	index := func(calls []string, verb, name string) int {
		for i, c := range calls {
			f := strings.Fields(c)
			if len(f) >= 2 && f[0] == verb && f[len(f)-1] == name {
				return i
			}
			if verb == "run" && f != nil && f[0] == "run" && strings.Contains(c, "--name "+name+" ") {
				return i
			}
		}
		return -1
	}
	running := func(name string) bool {
		data, err := os.ReadFile(filepath.Join(containers, name))
		return err == nil && strings.Contains(string(data), "state=running")
	}
	lastTarget := func() string {
		calls := strings.Split(readIfExists(filepath.Join(env.stateDir, "proxy_calls.log")), "\n")
		for i := len(calls) - 1; i >= 0; i-- {
			if f := strings.Fields(calls[i]); len(f) > 2 && f[1] == "deploy" {
				for j, a := range f {
					if a == "--target" && j+1 < len(f) {
						return f[j+1]
					}
				}
			}
		}
		return ""
	}

	deploy(1)
	if !running("testapp-web-v1") || lastTarget() != "testapp-web-v1:3000" {
		t.Fatalf("first deploy: running=%v target=%s", running("testapp-web-v1"), lastTarget())
	}

	calls := deploy(2)
	runAlt := index(calls, "run", "testapp-web-v1-r")
	if runAlt < 0 {
		t.Fatalf("second deploy did not start testapp-web-v1-r:\n%s", strings.Join(calls, "\n"))
	}
	for _, verb := range []string{"stop", "rm"} {
		if i := index(calls, verb, "testapp-web-v1"); i >= 0 && i < runAlt {
			t.Fatalf("the live container was %sped before its replacement ran:\n%s", verb, strings.Join(calls, "\n"))
		}
	}
	if lastTarget() != "testapp-web-v1-r:3000" {
		t.Fatalf("proxy target after second deploy = %s", lastTarget())
	}
	if !running("testapp-web-v1-r") {
		t.Fatal("testapp-web-v1-r not running")
	}
	if _, err := os.Stat(filepath.Join(containers, "testapp-web-v1")); err == nil {
		t.Fatal("the replaced same-version container was kept; it should be removed")
	}

	// The alternate name is the same declared state: nothing to converge.
	var out bytes.Buffer
	if err := deployer.Reconcile(ctx, &out, true); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !strings.Contains(out.String(), "in sync") {
		t.Fatalf("reconcile after a same-version redeploy reports drift:\n%s", out.String())
	}

	calls = deploy(3)
	runCanonical := index(calls, "run", "testapp-web-v1")
	if runCanonical < 0 {
		t.Fatalf("third deploy did not alternate back to testapp-web-v1:\n%s", strings.Join(calls, "\n"))
	}
	if i := index(calls, "stop", "testapp-web-v1-r"); i >= 0 && i < runCanonical {
		t.Fatalf("the live -r container was stopped before its replacement ran:\n%s", strings.Join(calls, "\n"))
	}
	if lastTarget() != "testapp-web-v1:3000" || !running("testapp-web-v1") {
		t.Fatalf("third deploy: target=%s running=%v", lastTarget(), running("testapp-web-v1"))
	}
	if _, err := os.Stat(filepath.Join(containers, "testapp-web-v1-r")); err == nil {
		t.Fatal("testapp-web-v1-r kept after the third deploy")
	}
}

// A version may itself end in "-r"; its container must never be confused
// with another version's alternate name.
func TestAlternateNameOnlyAppends(t *testing.T) {
	if got := alternateName("app-web-v1"); got != "app-web-v1-r" {
		t.Fatalf("alternateName = %s", got)
	}
	if got := alternateName("app-web-v1-r"); got != "app-web-v1-r-r" {
		t.Fatalf("alternateName of a version ending in -r = %s", got)
	}
}

// A change to a pulled image's config alone (its env here) is a new version:
// the container it replaces stays, and a rollback starts that container
// again as it was, with its old env, instead of creating one from the image
// with the current config. Afterwards the rolled-back container is the one
// the proxy, `qifa start` and re-registering pick, though it is older than
// the stopped one it replaced.
func TestRollbackRestoresAConfigOnlyChange(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	env := newIntegrationEnv(t)
	cfg := env.config(t, config.BuilderHostPerTarget, "local", "nginx:1.27-alpine", config.Registry{})
	cfg.Builder = nil
	delete(cfg.Servers, "worker")
	cfg.Accessories = nil
	server := cfg.Servers["web"]
	server.Port = 0
	cfg.Servers["web"] = server
	cfg.Env.Clear = map[string]string{"GREETING": "one"}

	store, err := state.NewStore(filepath.Join(env.root, ".qifa", "state.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	deployer, err := New(cfg, store, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if err := deployer.ProxyBoot(ctx); err != nil {
		t.Fatalf("proxy boot: %v", err)
	}
	callsLog := filepath.Join(env.stateDir, "docker_calls.log")
	containers := filepath.Join(env.stateDir, "containers")
	fail := func(what string, err error) {
		t.Helper()
		t.Fatalf("%s: %v\nstdout:\n%s\nstderr:\n%s\ndocker calls:\n%s", what, err, stdout.String(), stderr.String(), readIfExists(callsLog))
	}
	lastVersion := func() string {
		deployments, _, err := store.Snapshot()
		if err != nil || len(deployments) == 0 {
			t.Fatalf("no deployments: %v", err)
		}
		return deployments[len(deployments)-1].Version
	}
	stateOf := func(version string) string {
		data, err := os.ReadFile(filepath.Join(containers, "testapp-web-"+version))
		if err != nil {
			return "gone"
		}
		for _, l := range strings.Split(string(data), "\n") {
			if v, ok := strings.CutPrefix(l, "state="); ok {
				return v
			}
		}
		return "?"
	}
	lastTarget := func() string {
		calls := strings.Split(readIfExists(filepath.Join(env.stateDir, "proxy_calls.log")), "\n")
		for i := len(calls) - 1; i >= 0; i-- {
			f := strings.Fields(calls[i])
			if len(f) > 2 && f[1] == "deploy" {
				for j, a := range f {
					if a == "--target" && j+1 < len(f) {
						return strings.SplitN(f[j+1], ":", 2)[0]
					}
				}
			}
		}
		return ""
	}

	if err := deployer.Deploy(ctx); err != nil {
		fail("first deploy", err)
	}
	v1 := lastVersion()
	cfg.Env.Clear["GREETING"] = "two"
	if err := deployer.Deploy(ctx); err != nil {
		fail("second deploy", err)
	}
	v2 := lastVersion()
	digest1, _, _ := strings.Cut(v1, "-")
	digest2, _, _ := strings.Cut(v2, "-")
	if v1 == v2 || digest1 != digest2 {
		t.Fatalf("an env change should be a new version of the same image: %s then %s", v1, v2)
	}
	if stateOf(v1) != "exited" || stateOf(v2) != "running" {
		t.Fatalf("after the second deploy: %s %s, %s %s", v1, stateOf(v1), v2, stateOf(v2))
	}

	// A digest prefix names a version only when it names one.
	if err := deployer.Rollback(ctx, digest1); err == nil || !strings.Contains(err.Error(), "matches") {
		t.Fatalf("rollback to an ambiguous prefix: %v", err)
	}

	_ = os.Remove(callsLog)
	if err := deployer.Rollback(ctx, ""); err != nil {
		fail("rollback", err)
	}
	calls := readIfExists(callsLog)
	if !strings.Contains(calls, "start testapp-web-"+v1+"\n") {
		t.Fatalf("rollback didn't start the old container:\n%s", calls)
	}
	if strings.Contains(calls, "--name testapp-web-"+v1+" ") {
		t.Fatalf("rollback created %s anew instead of starting it as it was:\n%s", v1, calls)
	}
	data, _ := os.ReadFile(filepath.Join(containers, "testapp-web-"+v1))
	envFile := ""
	for _, l := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(l, "envfile="); ok {
			envFile = v
		}
	}
	if envFile != "/tmp/testapp-web-"+v1+".env" {
		t.Fatalf("the rolled-back container has env file %q", envFile)
	}
	if stateOf(v1) != "running" || stateOf(v2) != "exited" || lastTarget() != "testapp-web-"+v1 {
		t.Fatalf("after rollback: %s %s, %s %s, proxy -> %s", v1, stateOf(v1), v2, stateOf(v2), lastTarget())
	}

	if _, err := deployer.ReregisterProxy(ctx); err != nil {
		fail("reregister", err)
	}
	if lastTarget() != "testapp-web-"+v1 {
		t.Fatalf("re-registering routed to %s, not the running %s", lastTarget(), v1)
	}

	// Stopped and started again, it is the rolled-back version that comes
	// back, not the newer container.
	if err := deployer.Stop(ctx); err != nil {
		fail("stop", err)
	}
	if err := deployer.Start(ctx); err != nil {
		fail("start", err)
	}
	if stateOf(v1) != "running" || stateOf(v2) != "exited" || lastTarget() != "testapp-web-"+v1 {
		t.Fatalf("after stop and start: %s %s, %s %s, proxy -> %s", v1, stateOf(v1), v2, stateOf(v2), lastTarget())
	}

	// Forward again by the full version.
	if err := deployer.Rollback(ctx, v2); err != nil {
		fail("rollback to "+v2, err)
	}
	if stateOf(v2) != "running" || stateOf(v1) != "exited" || lastTarget() != "testapp-web-"+v2 {
		t.Fatalf("after rolling forward: %s %s, %s %s, proxy -> %s", v1, stateOf(v1), v2, stateOf(v2), lastTarget())
	}
}
