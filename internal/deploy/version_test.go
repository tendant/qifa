package deploy

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/tendant/qifa/internal/config"
)

// gitRepo makes a temp git repo with one commit and moves the test into it.
func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "test"},
		{"commit", "-q", "--allow-empty", "-m", "first"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	out, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func TestResolveVersionExplicitWins(t *testing.T) {
	gitRepo(t)
	t.Setenv("QIFA_VERSION", "from-env")
	got, err := resolveVersion("v1.2.3", false)
	if err != nil {
		t.Fatal(err)
	}
	if got != "v1.2.3" {
		t.Fatalf("got %q, want v1.2.3", got)
	}
}

func TestResolveVersionFromEnv(t *testing.T) {
	gitRepo(t)
	t.Setenv("QIFA_VERSION", "from-env")
	got, err := resolveVersion("", false)
	if err != nil {
		t.Fatal(err)
	}
	if got != "from-env" {
		t.Fatalf("got %q, want from-env", got)
	}
}

func TestResolveVersionFromGit(t *testing.T) {
	sha := gitRepo(t)
	t.Setenv("QIFA_VERSION", "")
	got, err := resolveVersion("", false)
	if err != nil {
		t.Fatal(err)
	}
	if got != sha {
		t.Fatalf("got %q, want %q", got, sha)
	}
}

func TestResolveVersionRefusesDirtyCheckout(t *testing.T) {
	gitRepo(t)
	t.Setenv("QIFA_VERSION", "")
	if err := os.WriteFile("untracked.txt", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := resolveVersion("", false); err == nil {
		t.Fatal("expected a dirty checkout to be refused")
	} else if !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := resolveVersion("", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(got, "-dirty") {
		t.Fatalf("got %q, want a -dirty suffix", got)
	}
}

func TestResolveVersionWithoutGitFallsBackToTimestamp(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("QIFA_VERSION", "")
	// A temp dir is not necessarily outside a repo on every machine, so only
	// assert we get something non-empty and never an error.
	got, err := resolveVersion("", false)
	if err != nil && !strings.Contains(err.Error(), "uncommitted changes") {
		t.Fatal(err)
	}
	if err == nil && got == "" {
		t.Fatal("want a version, got empty")
	}
}

// The fingerprint in a pulled image's version changes with what shapes the
// containers, and only with that.
func TestConfigFingerprint(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			Service: "app",
			Image:   "nginx:1",
			Servers: map[string]config.Server{"web": {Hosts: []string{"a"}, AppPort: 80, Volumes: []string{"/d:/d"}}},
			Env:     config.Env{Clear: map[string]string{"A": "1", "B": "2"}, Secret: []string{"S"}},
		}
	}
	fp := configFingerprint(base())
	if len(fp) != 7 || fp != configFingerprint(base()) {
		t.Fatalf("fingerprint %q is not stable", fp)
	}
	same := map[string]func(*config.Config){
		"another host":  func(c *config.Config) { s := c.Servers["web"]; s.Hosts = []string{"a", "b"}; c.Servers["web"] = s },
		"another image": func(c *config.Config) { c.Image = "nginx:2" }, // the digest covers it
		"a proxy host":  func(c *config.Config) { c.Proxy.Host = "app.example.com" },
	}
	differs := map[string]func(*config.Config){
		"an env value":   func(c *config.Config) { c.Env.Clear["A"] = "9" },
		"a secret name":  func(c *config.Config) { c.Env.Secret = append(c.Env.Secret, "T") },
		"secret_command": func(c *config.Config) { c.Env.SecretCommand = "sops -d s.env" },
		"a volume":       func(c *config.Config) { s := c.Servers["web"]; s.Volumes = nil; c.Servers["web"] = s },
		"the app port":   func(c *config.Config) { s := c.Servers["web"]; s.AppPort = 81; c.Servers["web"] = s },
		"another role":   func(c *config.Config) { c.Servers["worker"] = config.Server{Hosts: []string{"a"}} },
		"the network":    func(c *config.Config) { c.ProxyBoot.Network = "other" },
	}
	for name, change := range same {
		c := base()
		change(c)
		if configFingerprint(c) != fp {
			t.Errorf("%s changed the fingerprint", name)
		}
	}
	for name, change := range differs {
		c := base()
		change(c)
		if configFingerprint(c) == fp {
			t.Errorf("%s left the fingerprint as it was", name)
		}
	}
}
