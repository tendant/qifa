package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/tendant/qifa/internal/config"
	"github.com/tendant/qifa/internal/dockererr"
	"github.com/tendant/qifa/internal/ssh"
)

// Proxy is the runtime interface used by the deployer when registering and
// deregistering app routes. The proxy container itself is managed
// independently via the lifecycle methods on KamalProxy (Boot, Upgrade, etc.).
type Proxy interface {
	Deploy(context.Context, string, Target) error
	Remove(context.Context, string, string) error
	Stop(ctx context.Context, host, service, message string, drainTimeout time.Duration) error
	Resume(ctx context.Context, host, service string) error
}

type Target struct {
	Service string
	Host    string
	Port    int
}

type KamalProxy struct {
	client *ssh.Client
	app    config.Proxy
	boot   config.ProxyBoot
	// cli is how a route command reaches kamal-proxy on a host: through the
	// container, or the native binary and its socket. The arguments after
	// it are the same either way.
	cli string
	// qifaCertRoot is where tls.source: qifa certificates are read from:
	// inside the container (QifaCertRootInContainer) or on a native host.
	qifaCertRoot string
	// acmeCache, when set, is passed as --tls-acme-cache-path. The deploy
	// command defaults it from the *caller's* home directory, which is right
	// inside the container (same user as the server) and wrong for a native
	// proxy, where the deploy user would point the server at its own home.
	acmeCache string
}

const proxyContainerName = "kamal-proxy"

func New(client *ssh.Client, app config.Proxy, boot config.ProxyBoot) *KamalProxy {
	return &KamalProxy{client: client, app: app, boot: boot, cli: ContainerCLI(), qifaCertRoot: QifaCertRootInContainer}
}

// Native-proxy layout on a host. The server runs as NativeUser with HOME set
// to NativeStateDir (kamal-proxy keeps its state under $HOME/.config), and
// listens on NativeSocket, which members of NativeUser's group may use.
const (
	NativeUser       = "qifa-proxy"
	NativeUnit       = "qifa-proxy.service"
	NativeBinary     = "/opt/qifa/proxy/bin/kamal-proxy"
	NativeStateDir   = "/var/lib/qifa-proxy"
	NativeRuntimeDir = "/run/qifa-proxy"
	NativeSocket     = NativeRuntimeDir + "/kamal-proxy.sock"
	NativeACMECache  = NativeStateDir + "/.config/kamal-proxy/certs"
	// NativeQifaDir holds certificates qifa issues (tls.source: qifa) for a
	// native proxy: lego's --path, run by the deploy user. Group qifa-proxy,
	// setgid and group-writable, so the deploy user writes and the proxy
	// reads. Outside .config/kamal-proxy, which kamal-proxy creates 0700.
	NativeQifaDir = NativeStateDir + "/qifa"
)

// ContainerCLI is the command prefix that reaches the proxy container.
func ContainerCLI() string {
	return "docker exec " + shellQuote(proxyContainerName) + " kamal-proxy"
}

// NativeCLI is the command prefix that reaches a native proxy.
func NativeCLI() string {
	return "KAMAL_PROXY_SOCKET=" + shellQuote(NativeSocket) + " " + shellQuote(NativeBinary)
}

// NewNative returns a KamalProxy for a proxy running as a systemd service
// (config.native). Only route commands apply; the service itself is managed
// by internal/native.
func NewNative(client *ssh.Client, app config.Proxy) *KamalProxy {
	return &KamalProxy{client: client, app: app, cli: NativeCLI(), acmeCache: NativeACMECache, qifaCertRoot: NativeQifaDir + "/certificates"}
}

// Boot starts the kamal-proxy container on every host listed in
// boot.hosts. Idempotent: hosts where the container is already running are
// skipped. Creates the docker network and state volume on first boot.
func (k *KamalProxy) Boot(ctx context.Context) error {
	for _, host := range k.boot.Hosts {
		if err := k.BootOn(ctx, host); err != nil {
			return err
		}
	}
	return nil
}

// BootOn starts the proxy container on one host, as Boot does for each of
// boot.hosts. A deploy uses it to boot the proxy where it is missing.
func (k *KamalProxy) BootOn(ctx context.Context, host string) error {
	if _, err := k.client.Run(ctx, host, k.bootCommand()); err != nil {
		// `docker run` pulls kamal-proxy when it is missing, so booting
		// fails for the same registry/network reasons a deploy pull does —
		// and with far less visible output, since this runs buffered.
		return dockererr.Wrap(ctx, k.client, "boot proxy", host, k.Image(), 1, err)
	}
	return nil
}

// Image returns the fully qualified kamal-proxy image reference this proxy
// boots, so callers can pull it explicitly (with retries and diagnostics)
// before the boot itself.
func (k *KamalProxy) Image() string {
	imageRef := k.boot.Image
	if imageRef == "" {
		imageRef = "basecamp/kamal-proxy"
	}
	if k.boot.Version != "" {
		imageRef = imageRef + ":" + k.boot.Version
	}
	return imageRef
}

// Hosts returns the hosts the proxy is booted on.
func (k *KamalProxy) Hosts() []string { return k.boot.Hosts }

// EnsureRunning checks whether the proxy container is up on host. Returns a
// clear error if not, pointing the user at `qifa proxy boot`.
func (k *KamalProxy) EnsureRunning(ctx context.Context, host string) error {
	out, err := k.client.Run(ctx, host, "docker ps --filter "+shellQuote("name=^"+proxyContainerName)+" --format '{{.Names}}'")
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == proxyContainerName {
		return nil
	}
	return fmt.Errorf("kamal-proxy is not running on %s — run `qifa proxy boot` first: %w", host, ErrNotRunning)
}

// ErrNotRunning is wrapped by EnsureRunning when the host answered and the
// proxy container is not up, as opposed to the host not answering at all.
var ErrNotRunning = errors.New("proxy not running")

func (k *KamalProxy) Start(ctx context.Context) error {
	for _, host := range k.boot.Hosts {
		if _, err := k.client.Run(ctx, host, "docker start "+proxyContainerName); err != nil {
			return fmt.Errorf("start proxy on %s: %w", host, err)
		}
	}
	return nil
}

func (k *KamalProxy) StopProxy(ctx context.Context) error {
	for _, host := range k.boot.Hosts {
		if _, err := k.client.Run(ctx, host, "docker stop "+proxyContainerName+" >/dev/null 2>&1 || true"); err != nil {
			return fmt.Errorf("stop proxy on %s: %w", host, err)
		}
	}
	return nil
}

func (k *KamalProxy) Restart(ctx context.Context) error {
	if err := k.StopProxy(ctx); err != nil {
		return err
	}
	return k.Start(ctx)
}

// Upgrade re-creates the proxy container with the current boot config (e.g.
// to pick up a new image version). The state volume survives so registered
// routes persist.
func (k *KamalProxy) Upgrade(ctx context.Context) error {
	for _, host := range k.boot.Hosts {
		// Force recreate: rm then run.
		if _, err := k.client.Run(ctx, host, "docker rm -f "+proxyContainerName+" >/dev/null 2>&1 || true"); err != nil {
			return fmt.Errorf("upgrade (rm) on %s: %w", host, err)
		}
		if _, err := k.client.Run(ctx, host, k.bootCommand()); err != nil {
			return dockererr.Wrap(ctx, k.client, "upgrade proxy", host, k.Image(), 1, err)
		}
	}
	return nil
}

// RemoveProxy stops and removes the proxy container on every host. Does NOT
// remove the state volume (so route state survives) unless purge is true.
func (k *KamalProxy) RemoveProxy(ctx context.Context, purge bool) error {
	for _, host := range k.boot.Hosts {
		if _, err := k.client.Run(ctx, host, "docker rm -f "+proxyContainerName+" >/dev/null 2>&1 || true"); err != nil {
			return fmt.Errorf("remove proxy on %s: %w", host, err)
		}
		if purge {
			vol := k.boot.StateVolume
			if vol == "" {
				vol = "kamal-proxy-config"
			}
			if _, err := k.client.Run(ctx, host, "docker volume rm "+shellQuote(vol)+" >/dev/null 2>&1 || true"); err != nil {
				return fmt.Errorf("purge volume on %s: %w", host, err)
			}
		}
	}
	return nil
}

// Logs streams `docker logs --tail N [--follow] kamal-proxy` from each host
// to out, prefixed with the host name when there's more than one.
func (k *KamalProxy) Logs(ctx context.Context, lines int, follow bool, out io.Writer) error {
	cmd := fmt.Sprintf("docker logs --tail %d", lines)
	if follow {
		cmd += " --follow"
	}
	cmd += " " + proxyContainerName
	for _, host := range k.boot.Hosts {
		w := out
		if len(k.boot.Hosts) > 1 {
			fmt.Fprintf(out, "\n=== %s ===\n", host)
		}
		if err := k.client.Stream(ctx, host, cmd, w); err != nil {
			return err
		}
	}
	return nil
}

// Details prints `docker exec kamal-proxy kamal-proxy list` on each host so
// operators can see what's currently registered.
func (k *KamalProxy) Details(ctx context.Context, out io.Writer) error {
	for _, host := range k.boot.Hosts {
		if len(k.boot.Hosts) > 1 {
			fmt.Fprintf(out, "\n=== %s ===\n", host)
		}
		if err := k.client.Stream(ctx, host, k.cli+" list", out); err != nil {
			return err
		}
	}
	return nil
}

func (k *KamalProxy) bootCommand() string {
	httpPort := k.boot.HTTPPort
	if httpPort == 0 {
		httpPort = 80
	}
	httpsPort := k.boot.HTTPSPort
	if httpsPort == 0 {
		httpsPort = 443
	}
	imageRef := k.Image()
	network := k.boot.Network
	if network == "" {
		network = "kamal"
	}
	stateVolume := k.boot.StateVolume
	if stateVolume == "" {
		stateVolume = "kamal-proxy-config"
	}
	appsConfigDir := k.boot.AppsConfigDir
	if appsConfigDir == "" {
		appsConfigDir = ".kamal/proxy/apps-config"
	}
	// Docker reads a relative --volume source as a named VOLUME, and a name
	// containing "/" is rejected outright:
	//   ".kamal/proxy/apps-config" includes invalid characters for a local
	//   volume name … If you intended to pass a host directory, use absolute
	//   path.
	// The default apps_config_dir is relative, meaning "in the deploy user's
	// home" — which is where the mkdir below put it — so expand it against
	// $HOME on the remote side rather than handing docker a name.
	appsConfigPath, appsConfigMount := remotePath(appsConfigDir, "/home/kamal-proxy/.apps-config")
	publishFlags := publishArgs(httpPort, httpsPort, k.boot.BindIPs)
	// The log driver is named because max-size belongs to it: a daemon whose
	// default driver is journald or syslog rejects the option, and the run.
	command := strings.Join([]string{
		"echo '==> creating docker network " + network + "'",
		"docker network create " + shellQuote(network) + " >/dev/null 2>&1 || true",
		"mkdir -p " + appsConfigPath,
		"echo '==> starting " + proxyContainerName + " from " + imageRef + "'",
		"docker ps --filter " + shellQuote("name=^"+proxyContainerName) + " --format '{{.Names}}' | grep -qx " + shellQuote(proxyContainerName) + " || (docker rm -f " + shellQuote(proxyContainerName) + " >/dev/null 2>&1 || true; docker run -d --restart unless-stopped --name " + shellQuote(proxyContainerName) + " --network " + shellQuote(network) + " --volume " + shellQuote(stateVolume+":/home/kamal-proxy/.config/kamal-proxy") + " --volume " + appsConfigMount + " " + publishFlags + " --log-driver json-file --log-opt max-size=10m " + shellQuote(imageRef) + " kamal-proxy run)",
		// Wait for the container to actually be up. If it exited immediately
		// (bad port bind, bad image), print its logs before failing — otherwise
		// the operator sees only "exit status 1" with no reason at all.
		"for i in 1 2 3 4 5; do docker ps --filter " + shellQuote("name=^"+proxyContainerName) + " --format '{{.Names}}' | grep -qx " + shellQuote(proxyContainerName) + " && exit 0; sleep 1; done; " +
			"echo '==> " + proxyContainerName + " did not stay running; last container state and logs:' >&2; " +
			"docker inspect -f '{{.State.Status}} exit={{.State.ExitCode}} error={{.State.Error}}' " + shellQuote(proxyContainerName) + " >&2 2>/dev/null; " +
			"docker logs --tail 30 " + shellQuote(proxyContainerName) + " >&2 2>&1; exit 1",
	}, " && ")
	return command
}

// publishArgs returns the docker -p flags for the proxy. With no bindIPs,
// docker binds to 0.0.0.0 by default (one -p per port). With bindIPs, it
// emits one -p per IP per port so the proxy listens only on those IPs.
// IPv6 addresses are wrapped in [brackets] per docker's syntax.
func publishArgs(httpPort, httpsPort int, bindIPs []string) string {
	if len(bindIPs) == 0 {
		return fmt.Sprintf("-p %d:80 -p %d:443", httpPort, httpsPort)
	}
	var args []string
	for _, ip := range bindIPs {
		ip = formatBindIP(ip)
		args = append(args, fmt.Sprintf("-p %s:%d:80", ip, httpPort))
		args = append(args, fmt.Sprintf("-p %s:%d:443", ip, httpsPort))
	}
	return strings.Join(args, " ")
}

func formatBindIP(ip string) string {
	if strings.Contains(ip, ":") && !strings.HasPrefix(ip, "[") {
		return "[" + ip + "]"
	}
	return ip
}

func (k *KamalProxy) Deploy(ctx context.Context, host string, target Target) error {
	_, err := k.client.Run(ctx, host, k.cli+" "+k.deployArgs(target))
	return err
}

func (k *KamalProxy) Remove(ctx context.Context, host, service string) error {
	_, err := k.client.Run(ctx, host, k.cli+" remove "+shellQuote(service))
	return err
}

// Stop puts the service into maintenance mode: kamal-proxy returns the
// configured message (default 503-style) for incoming requests and drains
// in-flight requests over drainTimeout.
func (k *KamalProxy) Stop(ctx context.Context, host, service, message string, drainTimeout time.Duration) error {
	args := []string{k.cli, "stop", shellQuote(service)}
	if drainTimeout > 0 {
		args = append(args, "--drain-timeout", shellQuote(drainTimeout.String()))
	}
	if message != "" {
		args = append(args, "--message", shellQuote(message))
	}
	_, err := k.client.Run(ctx, host, strings.Join(args, " "))
	return err
}

// Resume brings a stopped service back online — kamal-proxy resumes routing
// requests to the previously registered target.
func (k *KamalProxy) Resume(ctx context.Context, host, service string) error {
	_, err := k.client.Run(ctx, host, k.cli+" resume "+shellQuote(service))
	return err
}

// remotePath renders a configured host path as two shell fragments: the path
// itself, and a "<path>:<dest>" volume argument. An absolute path is quoted
// as-is; a relative one (or a ~/ one) is anchored to the remote user's $HOME,
// which the remote shell expands. Adjacent quoted fragments concatenate into
// a single word in sh, so "$HOME"/'rel' is one path.
func remotePath(path, dest string) (quotedPath, quotedMount string) {
	rel := strings.TrimPrefix(path, "~/")
	if strings.HasPrefix(rel, "/") {
		return shellQuote(rel), shellQuote(rel + ":" + dest)
	}
	return `"$HOME"/` + shellQuote(rel), `"$HOME"/` + shellQuote(rel+":"+dest)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// deployCommand is the full command, as run inside the container.
func (k *KamalProxy) deployCommand(target Target) string {
	return "kamal-proxy " + k.deployArgs(target)
}

// deployArgs is `deploy <service> <flags>`, without the kamal-proxy prefix.
func (k *KamalProxy) deployArgs(target Target) string {
	args := []string{"deploy", shellQuote(target.Service)}
	for _, host := range k.hosts() {
		args = append(args, "--host", shellQuote(host))
	}
	healthPath := k.app.Healthcheck.Path
	if healthPath == "" {
		healthPath = "/up"
	}
	args = append(args,
		"--target", shellQuote(fmt.Sprintf("%s:%d", target.Host, target.Port)),
		"--health-check-path", shellQuote(healthPath),
		"--health-check-interval", shellQuote(k.app.Healthcheck.Interval.String()),
		"--health-check-timeout", shellQuote(k.app.Healthcheck.Timeout.String()),
		"--deploy-timeout", shellQuote(k.app.DeployTimeout.String()),
		"--drain-timeout", shellQuote(k.app.DrainTimeout.String()),
		"--target-timeout", shellQuote(k.app.TargetTimeout.String()),
	)
	// Left off unless set: kamal-proxy defaults the health check to the target
	// port, which is what every service but one wants.
	if k.app.Healthcheck.Port > 0 {
		args = append(args, "--health-check-port", strconv.Itoa(k.app.Healthcheck.Port))
	}
	if k.app.SSL {
		args = append(args, "--tls")
		if k.app.TLSRedirect != nil {
			args = append(args, "--tls-redirect="+strconv.FormatBool(*k.app.TLSRedirect))
		}
		if k.app.TLS != nil {
			switch k.app.TLS.Source {
			case "kamal":
				if k.app.TLS.Staging {
					args = append(args, "--tls-staging")
				}
				if k.acmeCache != "" {
					args = append(args, "--tls-acme-cache-path", shellQuote(k.acmeCache))
				}
			case "qifa":
				certPath, keyPath := certPaths(k.qifaCertRoot, PrimaryHost(k.app))
				args = append(args,
					"--tls-certificate-path", shellQuote(certPath),
					"--tls-private-key-path", shellQuote(keyPath),
				)
			case "static":
				args = append(args,
					"--tls-certificate-path", shellQuote(k.app.TLS.CertPath),
					"--tls-private-key-path", shellQuote(k.app.TLS.KeyPath),
				)
			}
		}
	}
	if k.app.ForwardHeaders != nil {
		args = append(args, "--forward-headers="+strconv.FormatBool(*k.app.ForwardHeaders))
	}
	for _, prefix := range k.app.PathPrefixes {
		args = append(args, "--path-prefix", shellQuote(prefix))
	}
	if k.app.StripPathPrefix != nil {
		args = append(args, "--strip-path-prefix="+strconv.FormatBool(*k.app.StripPathPrefix))
	}
	return strings.Join(args, " ")
}

func (k *KamalProxy) hosts() []string {
	hosts := make([]string, 0, len(k.app.Hosts)+1)
	if k.app.Host != "" {
		hosts = append(hosts, k.app.Host)
	}
	hosts = append(hosts, k.app.Hosts...)
	return hosts
}

// PrimaryHost returns the canonical hostname used as the cert filename
// for source: qifa. Prefers Proxy.Host; falls back to the first entry
// in Proxy.Hosts.
func PrimaryHost(p config.Proxy) string {
	if p.Host != "" {
		return p.Host
	}
	if len(p.Hosts) > 0 {
		return p.Hosts[0]
	}
	return ""
}

// QifaCertRootInContainer is where qifa-managed certs live inside the
// kamal-proxy container, under its state-volume mount. lego writes to
// the same volume at <volume>/qifa/certificates/<host>.{crt,key}.
const QifaCertRootInContainer = "/home/kamal-proxy/.config/kamal-proxy/qifa/certificates"

// QifaCertPaths returns the cert and key paths kamal-proxy reads when
// source: qifa is in effect for the given proxy host.
func QifaCertPaths(host string) (cert, key string) {
	return certPaths(QifaCertRootInContainer, host)
}

func certPaths(root, host string) (cert, key string) {
	if root == "" {
		root = QifaCertRootInContainer
	}
	return root + "/" + host + ".crt", root + "/" + host + ".key"
}
