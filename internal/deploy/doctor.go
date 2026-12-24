package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/tendant/qifa/internal/dockererr"
	"github.com/tendant/qifa/internal/fleet"
	"github.com/tendant/qifa/internal/proxy"
	"github.com/tendant/qifa/internal/registry"
	sshpkg "github.com/tendant/qifa/internal/ssh"
)

// Doctor runs the checks that a deploy silently depends on — SSH, the Docker
// daemon, DNS/TCP/TLS to the registry, credentials, disk, clock, proxy — and
// prints a per-host report. It exists because those dependencies otherwise
// only announce themselves as a failed `docker pull` halfway through a deploy,
// on one host, with the reason buried in progress output.
//
// It changes nothing on the hosts: every check is a read.
func (d *Deployer) Doctor(ctx context.Context, out io.Writer) error {
	if len(d.doctorTargets()) == 0 {
		return fmt.Errorf("no hosts configured")
	}
	fmt.Fprintf(out, "qifa doctor — service %s, image %s\n", d.cfg.Service, d.cfg.Image)
	fmt.Fprintf(out, "registry endpoint: %s\n", dockererr.RegistryHost(d.cfg.Image))
	if c := d.doctorCredentials(); c.Status == "FAIL" {
		fmt.Fprintf(out, "%s: FAIL — %s\n", c.Name, c.Detail)
	} else {
		fmt.Fprintf(out, "%s: %s\n", c.Name, c.Detail)
	}
	// Each host prints as soon as it is checked: a slow one can take a minute.
	r, err := d.doctorReport(ctx, func(h fleet.DoctorHost) {
		fmt.Fprintf(out, "\n=== %s  [%s]\n", h.Host, strings.Join(h.Roles, ", "))
		printChecks(out, h.Checks)
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "")
	if err := DoctorErr(r); err != nil {
		return err
	}
	fmt.Fprintln(out, "all checks passed")
	return nil
}

// DoctorErr is the error `qifa doctor` exits with for r, or nil when every
// host passed.
func DoctorErr(r fleet.DoctorReport) error {
	if r.Failed > 0 {
		return fmt.Errorf("%d check(s) failed — see the FAIL lines above", r.Failed)
	}
	return nil
}

// DoctorReport runs the checks Doctor prints, as data, for `qifa doctor
// --json`. Hosts are checked one after another, as in the text form.
func (d *Deployer) DoctorReport(ctx context.Context) (fleet.DoctorReport, error) {
	return d.doctorReport(ctx, nil)
}

// doctorReport checks every host, telling each, if set, about a host as soon
// as its checks are done.
func (d *Deployer) doctorReport(ctx context.Context, each func(fleet.DoctorHost)) (fleet.DoctorReport, error) {
	targets := d.doctorTargets()
	if len(targets) == 0 {
		return fleet.DoctorReport{}, fmt.Errorf("no hosts configured")
	}
	r := fleet.NewDoctorReport(d.cfg.Service, "docker")
	r.Checks = append(r.Checks, d.doctorCredentials())
	for _, target := range targets {
		checks, _ := d.doctorHost(ctx, target, d.cfg.Image)
		converted := make([]fleet.Check, len(checks))
		for i, c := range checks {
			converted[i] = fleet.Check{Name: c.Name, Status: c.Status, Detail: strings.TrimSpace(c.Detail)}
		}
		r.AddHost(target.host, target.roles, converted)
		if each != nil {
			each(r.Hosts[len(r.Hosts)-1])
		}
	}
	return r, nil
}

// doctorCredentials checks the registry password where qifa runs, not on the
// hosts. A missing one fails every host's registry pull check too, which is
// what counts toward the exit status.
func (d *Deployer) doctorCredentials() fleet.Check {
	const name = "registry credentials"
	if !d.cfg.Registry.Enabled() {
		return fleet.Check{Name: name, Status: "info", Detail: "none configured (anonymous pulls only)"}
	}
	if _, ok := os.LookupEnv(d.cfg.Registry.PasswordEnv); ok {
		return fleet.Check{Name: name, Status: "ok", Detail: fmt.Sprintf("%s is set for user %q", d.cfg.Registry.PasswordEnv, d.cfg.Registry.Username)}
	}
	return fleet.Check{Name: name, Status: "FAIL", Detail: fmt.Sprintf("%s is not set in this shell; every host will fail to authenticate", d.cfg.Registry.PasswordEnv)}
}

type doctorTarget struct {
	host  string
	roles []string
}

// doctorTargets collects every host qifa will touch, with the reasons it is
// involved (app role, proxy, builder, accessory).
func (d *Deployer) doctorTargets() []doctorTarget {
	roles := map[string][]string{}
	add := func(host, role string) {
		if strings.TrimSpace(host) == "" {
			return
		}
		for _, existing := range roles[host] {
			if existing == role {
				return
			}
		}
		roles[host] = append(roles[host], role)
	}
	for role, server := range d.cfg.Servers {
		for _, host := range server.Hosts {
			add(host, "app/"+role)
		}
	}
	for _, host := range proxyBootFor(d.cfg).Hosts {
		add(host, "proxy")
	}
	for name, accessory := range d.cfg.Accessories {
		add(accessory.Host, "accessory/"+name)
	}
	if d.cfg.Builder != nil && d.cfg.Builder.IsRemote() {
		add(d.cfg.Builder.Host, "builder")
	}
	hosts := make([]string, 0, len(roles))
	for host := range roles {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	targets := make([]doctorTarget, 0, len(hosts))
	for _, host := range hosts {
		targets = append(targets, doctorTarget{host: host, roles: roles[host]})
	}
	return targets
}

func (d *Deployer) doctorHost(ctx context.Context, target doctorTarget, image string) ([]dockererr.Check, int) {
	var checks []dockererr.Check
	failed := 0
	record := func(c dockererr.Check) {
		if c.Status == "FAIL" {
			failed++
		}
		checks = append(checks, c)
	}

	start := time.Now()
	transport := "ssh"
	if sshpkg.IsLocal(target.host) {
		transport = "transport"
	}
	if _, err := d.ssh.Run(ctx, target.host, "echo ok"); err != nil {
		record(dockererr.Check{Name: transport, Status: "FAIL", Detail: err.Error()})
		// Nothing else can be checked without a shell.
		return checks, failed
	}
	if sshpkg.IsLocal(target.host) {
		record(dockererr.Check{Name: transport, Status: "ok", Detail: "local shell — this machine, no SSH"})
	} else {
		record(dockererr.Check{Name: transport, Status: "ok", Detail: fmt.Sprintf("connected in %s", time.Since(start).Round(time.Millisecond))})
	}

	report := dockererr.Diagnose(ctx, d.ssh, target.host, image)
	if report.Err != nil {
		record(dockererr.Check{Name: "diagnostics", Status: "FAIL", Detail: report.Err.Error()})
		return checks, failed
	}
	for _, c := range report.Checks {
		// An image each host builds is never pulled: whether it is cached
		// says nothing about the deploy.
		if c.Name == "image-cached" && d.cfg.Builder.IsPerTarget() {
			c = dockererr.Check{Name: c.Name, Status: "info", Detail: "built on this host by each deploy (builder: per_target)"}
		}
		record(c)
	}

	record(d.doctorRegistryAuth(ctx, target.host, image))

	if networks := d.joinedNetworks(target.host); len(networks) > 0 {
		missing, err := d.remoteDocker.MissingNetworks(ctx, target.host, networks)
		switch {
		case err != nil:
			record(dockererr.Check{Name: "networks", Status: "FAIL", Detail: err.Error()})
		case len(missing) > 0:
			record(dockererr.Check{Name: "networks", Status: "FAIL", Detail: "missing " + strings.Join(missing, ", ") + " — start the Compose project that owns them, or docker network create"})
		default:
			record(dockererr.Check{Name: "networks", Status: "ok", Detail: strings.Join(networks, ", ")})
		}
	}

	if d.usesProxy() {
		proxyRunning := false
		if err := d.proxy.EnsureRunning(ctx, target.host); err != nil {
			switch {
			case !hostInList(target.host, proxyBootFor(d.cfg).Hosts):
				record(dockererr.Check{Name: "kamal-proxy", Status: "info", Detail: "not running on this host (not a proxy host)"})
			case d.autoBootsProxy() && errors.Is(err, proxy.ErrNotRunning):
				record(dockererr.Check{Name: "kamal-proxy", Status: "info", Detail: "not running — the next deploy boots it (or run `qifa proxy boot`)"})
			default:
				record(dockererr.Check{Name: "kamal-proxy", Status: "FAIL", Detail: "not running — run `qifa proxy boot`"})
			}
		} else {
			proxyRunning = true
			record(dockererr.Check{Name: "kamal-proxy", Status: "ok", Detail: "running"})
		}
		// The names and ports kamal-proxy serves, on a host it serves them
		// from. A local host is this machine, where the checks mean nothing.
		if d.autoBootsProxy() && hostInList(target.host, proxyBootFor(d.cfg).Hosts) && !sshpkg.IsLocal(target.host) {
			for _, c := range d.doctorDomain(ctx, target.host, proxyRunning) {
				record(c)
			}
		}
	}
	return checks, failed
}

// registryCheckTimeout bounds doctorRegistryAuth's manifest lookup. A variable
// so tests need not wait it out.
var registryCheckTimeout = 45 * time.Second

// doctorRegistryAuth asks the host to resolve the image's manifest. That
// exercises DNS, TLS, authentication and repository permissions in one shot —
// the whole pull path, minus the layer download.
func (d *Deployer) doctorRegistryAuth(ctx context.Context, host, image string) dockererr.Check {
	if d.cfg.IsLocalSource() {
		return dockererr.Check{Name: "registry pull", Status: "info", Detail: "source: local — qifa never pulls this image"}
	}
	if d.cfg.Builder.IsPerTarget() {
		return dockererr.Check{Name: "registry pull", Status: "info", Detail: "builder: per_target — each host builds this image; qifa never pulls it"}
	}
	if !strings.Contains(image, ":") && !strings.Contains(image, "@") {
		image += ":latest"
	}
	dockerConfigDir := ""
	if d.cfg.Registry.Enabled() {
		var err error
		dockerConfigDir, err = registry.Login(ctx, d.ssh, d.cfg.Registry, host)
		if err != nil {
			return dockererr.Check{Name: "registry pull", Status: "FAIL", Detail: "could not upload registry credentials: " + err.Error()}
		}
	}
	cmd := "docker manifest inspect " + shellQuoteB(image) + " >/dev/null"
	if dockerConfigDir != "" {
		cmd = "DOCKER_CONFIG=" + shellQuoteB(dockerConfigDir) + " " + cmd
	}
	checkCtx, cancel := context.WithTimeout(ctx, registryCheckTimeout)
	defer cancel()
	if _, err := d.ssh.Run(checkCtx, host, cmd); err != nil {
		// Running out of time proves nothing: `docker manifest inspect` fetches
		// every platform's manifest in turn, which a slow mirror can drag out
		// past the limit while a pull, which needs one, works. A registry that
		// can't be reached at all fails the https check.
		if errors.Is(checkCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return dockererr.Check{Name: "registry pull", Status: "warn", Detail: fmt.Sprintf("no answer about the manifest within %s; the registry or mirror is slow, and a pull may still work", registryCheckTimeout)}
		}
		output := strings.TrimSpace(dockererr.Output(err))
		// `docker manifest` is gated behind experimental CLI features on older
		// clients. That is not a registry problem, so don't report it as one.
		if strings.Contains(strings.ToLower(output), "experimental") {
			return dockererr.Check{Name: "registry pull", Status: "warn", Detail: "docker manifest is disabled on this client; could not verify credentials without pulling"}
		}
		cause, known := dockererr.ClassifyErr(err)
		detail := firstLine(output)
		if known {
			detail = cause.Summary + " — " + detail
		}
		return dockererr.Check{Name: "registry pull", Status: "FAIL", Detail: detail}
	}
	return dockererr.Check{Name: "registry pull", Status: "ok", Detail: "manifest for " + image + " is reachable and authorized"}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func hostInList(host string, hosts []string) bool {
	for _, h := range hosts {
		if h == host {
			return true
		}
	}
	return false
}

func (d *Deployer) usesProxy() bool {
	for role, server := range d.cfg.Servers {
		if serverUsesProxy(role, server) {
			return true
		}
	}
	return false
}

func printChecks(out io.Writer, checks []fleet.Check) {
	width := 0
	for _, c := range checks {
		if len(c.Name) > width {
			width = len(c.Name)
		}
	}
	for _, c := range checks {
		detail := strings.Join(strings.Fields(c.Detail), " ") // one line, no runs of space
		if len(detail) > 400 {
			detail = detail[:400] + "…"
		}
		fmt.Fprintf(out, "  %-*s  %-4s  %s\n", width, c.Name, c.Status, detail)
	}
}

// joinedNetworks is every network besides the estate one that a container
// on host is configured to join, sorted and without repeats.
func (d *Deployer) joinedNetworks(host string) []string {
	set := map[string]bool{}
	for _, server := range d.cfg.Servers {
		if hostInList(host, server.Hosts) {
			for _, n := range server.Networks {
				set[n] = true
			}
		}
	}
	for _, accessory := range d.cfg.Accessories {
		if accessory.Host == host {
			for _, n := range accessory.Networks {
				set[n] = true
			}
		}
	}
	networks := make([]string, 0, len(set))
	for n := range set {
		networks = append(networks, n)
	}
	sort.Strings(networks)
	return networks
}
