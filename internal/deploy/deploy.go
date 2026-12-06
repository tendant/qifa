package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/tendant/qifa/internal/config"
	"github.com/tendant/qifa/internal/docker"
	"github.com/tendant/qifa/internal/fleet"
	"github.com/tendant/qifa/internal/hooks"
	"github.com/tendant/qifa/internal/lock"
	"github.com/tendant/qifa/internal/logs"
	"github.com/tendant/qifa/internal/proxy"
	"github.com/tendant/qifa/internal/registry"
	"github.com/tendant/qifa/internal/secrets"
	"github.com/tendant/qifa/internal/ssh"
	"github.com/tendant/qifa/internal/state"
	"github.com/tendant/qifa/internal/version"
)

type Deployer struct {
	cfg    *config.Config
	store  *state.Store
	log    *logs.Logger
	stderr io.Writer

	localDocker  *docker.Local
	remoteDocker *docker.Remote
	ssh          *ssh.Client
	proxy        *proxy.KamalProxy
	stdout       io.Writer

	// version, when set, overrides the version derived from git. allowDirty
	// permits deploying a checkout with uncommitted changes.
	version    string
	allowDirty bool

	// preferLocalImages resolves a tag against the image the host already has
	// instead of asking the registry. Set by Reconcile; see pullImage.
	preferLocalImages bool

	// dockerInVM caches, per host, whether its docker daemon runs in a VM
	// (see healthCheck). Rollouts deploy hosts in parallel, hence the mutex.
	dockerInVMMu sync.Mutex
	dockerInVM   map[string]bool
}

// probeImage runs the health probe inside the docker network on a host that
// cannot reach container addresses itself, when the app's own image cannot
// (no shell, or neither curl nor wget). busybox has wget and a shell in about
// 2 MB; it is pulled only where it is missing.
const probeImage = "busybox:1.37"

// PinVersion fixes the version this deploy ships instead of deriving one from
// the checkout. An empty version leaves the derivation in place.
func (d *Deployer) PinVersion(version string, allowDirty bool) {
	d.version = strings.TrimSpace(version)
	d.allowDirty = allowDirty
}

func New(cfg *config.Config, store *state.Store, stdout, stderr io.Writer) (*Deployer, error) {
	sshClient := ssh.New(cfg.SSH)
	return &Deployer{
		cfg:          cfg,
		store:        store,
		log:          logs.New(stdout),
		stderr:       stderr,
		localDocker:  docker.NewLocal(),
		remoteDocker: docker.NewRemote(sshClient, stdout),
		ssh:          sshClient,
		proxy:        proxy.New(sshClient, cfg.ProxyRoute(), proxyBootFor(cfg)),
		stdout:       stdout,
	}, nil
}

func (d *Deployer) Deploy(ctx context.Context) error {
	imageRef, version, err := d.resolveImage(ctx)
	if err != nil {
		return err
	}
	d.log.Printf("deploying %s", imageRef)
	d.log.Printf("acquiring lock on %v", d.uniqueHosts())
	locker := lock.New(d.ssh, d.cfg.Service, d.uniqueHosts())
	if err := locker.Acquire(ctx, version); err != nil {
		return err
	}
	defer func() {
		if err := locker.Release(context.Background()); err != nil {
			d.log.Printf("warning: %v", err)
		}
	}()
	deployment := state.Deployment{
		ID:        deploymentID(version),
		Service:   d.cfg.Service,
		Version:   version,
		Image:     imageRef,
		Status:    state.StatusPending,
		StartedAt: time.Now().UTC(),
	}
	if err := d.store.AppendDeployment(deployment); err != nil {
		return err
	}

	if err := hooks.Run(ctx, d.cfg.Hooks.PreBuild, map[string]string{"QIFA_VERSION": version}); err != nil {
		return err
	}
	if err := d.SyncFiles(ctx); err != nil {
		return d.failDeployment(deployment, err)
	}
	d.log.Printf("sweeping stale containers")
	if err := d.SweepStaleContainers(ctx); err != nil {
		return d.failDeployment(deployment, err)
	}
	if d.cfg.Builder != nil {
		if err := d.updateStatus(deployment, state.StatusBuilding); err != nil {
			return err
		}
		d.log.Printf("building image %s", imageRef)
	} else {
		d.log.Printf("deploying external image %s", imageRef)
	}
	if err := d.prepareImage(ctx, deployment, imageRef); err != nil {
		return d.failDeployment(deployment, err)
	}

	envFile, err := secrets.Render(d.cfg.Env.Clear, d.cfg.Env.Secret, d.cfg.Env.SecretCommand)
	if err != nil {
		return d.failDeployment(deployment, err)
	}

	for _, role := range orderedRoles(d.cfg.Servers) {
		server := d.cfg.Servers[role]
		if err := d.rolloutRole(ctx, deployment, role, server, imageRef, envFile); err != nil {
			return d.failDeployment(deployment, err)
		}
	}

	if err := d.updateStatus(deployment, state.StatusSucceeded); err != nil {
		return err
	}
	if err := hooks.Run(ctx, d.cfg.Hooks.PostDeploy, map[string]string{"QIFA_VERSION": version}); err != nil {
		return err
	}
	if err := d.Prune(ctx); err != nil {
		d.log.Printf("prune warning: %v", err)
	}
	d.log.Printf("deployment %s succeeded", deployment.ID)
	for _, url := range d.appURLs() {
		d.log.Printf("live at %s", url)
	}
	return nil
}

// appURLs returns the addresses this deploy is reachable at. The scheme comes
// from proxy.ssl rather than being assumed: printing an https:// address for
// an app served over plain HTTP sends people to a port with no certificate
// behind it.
func (d *Deployer) appURLs() []string {
	var urls []string
	hosts := make([]string, 0, len(d.cfg.Proxy.Hosts)+1)
	if d.cfg.Proxy.Host != "" {
		hosts = append(hosts, d.cfg.Proxy.Host)
	}
	hosts = append(hosts, d.cfg.Proxy.Hosts...)
	for _, host := range hosts {
		urls = append(urls, proxyURL(host, d.cfg.Proxy.SSL, d.cfg.ProxyBoot.HTTPPort, d.cfg.ProxyBoot.HTTPSPort))
	}
	return urls
}

// proxyURL builds the address a browser would use: the scheme follows ssl, and
// a non-default port is spelled out, since that is exactly the case where
// guessing the URL goes wrong.
func proxyURL(host string, ssl bool, httpPort, httpsPort int) string {
	scheme, port, standard := "http", httpPort, 80
	if ssl {
		scheme, port, standard = "https", httpsPort, 443
	}
	if port == 0 {
		port = standard
	}
	// A host that already carries a port (an IP:port target) keeps it.
	if port == standard || strings.Contains(host, ":") {
		return fmt.Sprintf("%s://%s/", scheme, host)
	}
	return fmt.Sprintf("%s://%s:%d/", scheme, host, port)
}

func (d *Deployer) Prune(ctx context.Context) error {
	retain := d.cfg.Retain()
	if retain <= 0 {
		retain = 5
	}
	hosts := d.uniqueHosts()
	for _, host := range hosts {
		for _, role := range orderedRoles(d.cfg.Servers) {
			containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
			if err != nil {
				return err
			}
			stopped := make([]docker.ContainerInfo, 0, len(containers))
			for _, c := range containers {
				if c.State == "running" || c.State == "restarting" {
					continue
				}
				stopped = append(stopped, c)
			}
			if len(stopped) <= retain {
				continue
			}
			for _, c := range stopped[retain:] {
				if err := d.remoteDocker.StopAndRemove(ctx, host, c.Name); err != nil {
					return err
				}
			}
		}
		if err := d.remoteDocker.PruneDanglingImages(ctx, host, d.cfg.Service); err != nil {
			return err
		}
	}
	return nil
}

func (d *Deployer) uniqueHosts() []string {
	seen := map[string]struct{}{}
	var hosts []string
	add := func(host string) {
		if host == "" {
			return
		}
		if _, ok := seen[host]; ok {
			return
		}
		seen[host] = struct{}{}
		hosts = append(hosts, host)
	}
	for _, role := range orderedRoles(d.cfg.Servers) {
		for _, host := range d.cfg.Servers[role].Hosts {
			add(host)
		}
	}
	// An accessory can sit on a host no role runs on, and it may mount a
	// file from files: — which would otherwise never be delivered there.
	for _, name := range sortedAccessoryNames(d.cfg.Accessories) {
		add(d.cfg.Accessories[name].Host)
	}
	return hosts
}

func (d *Deployer) rolloutRole(ctx context.Context, deployment state.Deployment, role string, server config.Server, imageRef string, envFile []byte) error {
	buildOnHost := d.cfg.Builder.IsPerTarget()
	return fleet.Batches(ctx, server.Hosts, d.cfg.Rollout, nil, func(ctx context.Context, host string) error {
		err := d.deployHost(ctx, deployment, role, host, server, imageRef, envFile, buildOnHost, "")
		// With several hosts, say which one failed.
		if err != nil && len(server.Hosts) > 1 {
			return fmt.Errorf("%s: %w", host, err)
		}
		return err
	})
}

// deployHost puts deployment's version live on one host for one role. With
// reuse, the name of an existing (stopped) container of that version, it
// starts that container as it is, with its own env and settings, instead of
// creating one from imageRef: what a rollback does when the container it goes
// back to is still there.
func (d *Deployer) deployHost(ctx context.Context, deployment state.Deployment, role, host string, server config.Server, imageRef string, envFile []byte, buildOnHost bool, reuse string) error {
	containerName := d.containerName(role, deployment.Version)
	if reuse != "" {
		containerName = reuse
	}
	appPort := d.appPort(role, server)
	useProxy := serverUsesProxy(role, server)

	if err := d.appendEvent(deployment.ID, host, role, "connecting", "connecting to host"); err != nil {
		return err
	}
	d.log.Printf("connecting to %s", host)
	if err := d.remoteDocker.EnsureDocker(ctx, host); err != nil {
		return err
	}
	if useProxy {
		d.log.Printf("checking proxy on %s", host)
		if err := d.ensureProxy(ctx, host); err != nil {
			return err
		}
	}
	// Networks another tool owns (a Compose project's) are checked here,
	// before anything is pulled or stopped: a non-overlapping role stops its
	// running container before starting the new one, and finding out then
	// would leave the role down.
	if err := d.ensureNetworks(ctx, host, server.Networks); err != nil {
		return err
	}
	previous, err := d.findRunningContainerInfo(ctx, host, role)
	if err != nil {
		return err
	}
	previousContainer := previous.Name
	// Redeploying the live version: the running container already holds this
	// name, and replacing it in place leaves kamal-proxy nothing to route to
	// between the old container going and the new one answering — a failed
	// request or two. Where the two may overlap (a proxied role with no
	// contested ports, see below), the new one takes the alternate name
	// instead, runs beside the old one, and takes over when the proxy
	// switches. Successive redeploys of one version alternate between the two
	// names. The old container cannot be renamed out of the way: the proxy
	// reaches it by name, so renaming it would break the route it is serving.
	overlaps := useProxy && len(server.ExtraPorts) == 0
	if reuse == "" && overlaps && previousContainer == containerName {
		containerName = alternateName(containerName)
	}
	sameVersion := previousContainer != "" && previous.Version == deployment.Version
	// Reusing the container that is already serving: nothing to start or
	// stop, only the route and the checks below.
	alreadyLive := reuse != "" && previousContainer == reuse
	remoteEnv := fmt.Sprintf("/tmp/%s.env", containerName)
	if reuse == "" {
		if err := d.ssh.Upload(ctx, host, remoteEnv, envFile, 0o600); err != nil {
			return err
		}
	}
	if reuse != "" {
		// The container has its image already.
	} else if buildOnHost {
		if err := d.updateStatus(deployment, state.StatusBuilding); err != nil {
			return err
		}
		d.log.Printf("building on %s", host)
		if err := d.remoteDocker.Build(ctx, host, d.cfg, imageRef); err != nil {
			return err
		}
	} else if d.cfg.IsLocalSource() {
		// Image presence was verified across all hosts in resolveImage; there
		// is nothing to pull.
	} else if d.cfg.Registry.Enabled() || d.cfg.Builder == nil {
		dockerConfigDir := ""
		if d.cfg.Registry.Enabled() {
			var err error
			dockerConfigDir, err = registry.Login(ctx, d.ssh, d.cfg.Registry, host)
			if err != nil {
				return err
			}
		}
		if err := d.updateStatus(deployment, state.StatusPulling); err != nil {
			return err
		}
		if err := d.pullImage(ctx, host, dockerConfigDir, imageRef); err != nil {
			return err
		}
	}
	if err := d.updateStatus(deployment, state.StatusStarting); err != nil {
		return err
	}
	publishedPort := 0
	containerPort := 0
	if !useProxy {
		publishedPort = server.Port
		containerPort = appPort
	}
	// Two versions of a non-proxied role cannot run side by side, so the
	// previous one goes before the new one starts. There are two distinct
	// reasons and a role can have either:
	//
	//   a published host port, which only one container can hold — docker
	//   refuses the second with "port is already allocated";
	//
	//   the "<service>-<role>" network alias below, which docker will happily
	//   let both claim and then round-robin between, so a deploy would send
	//   half of every caller's traffic to the version being replaced.
	//
	// Only proxied roles overlap, and that is the point of them: kamal-proxy
	// health-checks the new container before switching, and neither a port nor
	// an alias is contested while it does. Its extra_ports still are.
	//
	// When the version is unchanged the old container goes here too, for the
	// same reasons; only an overlapping role keeps it until the switch.
	if previousContainer != "" && !overlaps && !alreadyLive {
		reason := "it holds the service alias and would otherwise share it"
		if !useProxy && server.Port > 0 || len(server.ExtraPorts) > 0 {
			reason = "it holds a published host port"
		}
		d.log.Printf("stopping %s first: %s", previousContainer, reason)
		if err := d.remoteDocker.StopContainer(ctx, host, previousContainer); err != nil {
			return err
		}
		previousContainer = ""
	}
	// Every app container joins the same docker network as the proxy and the
	// accessories (proxy_boot.network, default "kamal"), whether or not it is
	// proxied. A role that opts out of the proxy is still part of the estate:
	// it has to reach its own accessories by name, and its peers have to reach
	// it. On the default bridge it could do neither — docker's embedded DNS
	// does not serve that network — so an internal-only service, one
	// deliberately without a public hostname, could not be expressed at all.
	containerNetwork := d.cfg.ProxyBoot.Network
	// A non-proxied role also answers to "<service>-<role>", because nothing
	// else names it: the container name carries the version and changes on
	// every deploy, and there is no proxy hostname to address instead. Peers
	// use http://<service>-<role>:<app_port> and keep working across a version
	// bump — the same shape as an accessory's "<service>-accessory-<name>".
	// Per role rather than per service so two non-proxied roles cannot both
	// claim one name and have docker round-robin between them.
	//
	// Deliberately not done for a proxied role. There, the old container is
	// still running while the new one health-checks, so a shared alias would
	// resolve to either version for the length of a rollout; kamal-proxy
	// addresses those by container name and needs no alias.
	var networkAliases []string
	if !useProxy {
		networkAliases = []string{d.cfg.Service + "-" + role}
	}
	labels := map[string]string{
		docker.LabelService: d.cfg.Service,
		docker.LabelRole:    role,
		docker.LabelVersion: deployment.Version,
	}
	switch {
	case alreadyLive:
		d.log.Printf("%s is already the one serving on %s", containerName, host)
	case reuse != "":
		d.log.Printf("starting %s on %s as it was (its own env and settings)", containerName, host)
		if err := d.remoteDocker.StartContainer(ctx, host, containerName); err != nil {
			return err
		}
	default:
		if err := d.remoteDocker.StopAndRemove(ctx, host, containerName); err != nil {
			return err
		}
		if err := d.remoteDocker.RunContainer(ctx, host, containerName, imageRef, remoteEnv, server.Cmd.ShellString(), containerNetwork, labels, server.Volumes, publishedPort, containerPort, server.Privileged, server.GPUs, server.ExtraPorts, networkAliases, server.Networks); err != nil {
			_ = d.remoteDocker.StopAndRemove(ctx, host, containerName)
			return err
		}
	}
	if err := d.updateStatus(deployment, state.StatusHealthChecking); err != nil {
		return err
	}
	// The healthcheck runs over SSH on the host the container is on. A
	// published host port is probed over that host's loopback; anything else
	// is reached across the docker bridge by literal IP, because the host's
	// DNS cannot resolve container names from outside the network.
	//
	// An internal-only role has no published port at all, so it takes the IP
	// path too — otherwise it would fall through to healthCheck's port-0
	// branch, which only asks whether the process is up and says nothing about
	// whether it serves.
	healthcheckHost := "127.0.0.1"
	healthPort := appPort
	// A probe port of its own, when the app port cannot answer one — a service
	// that authenticates every path it serves refuses the probe, and a refused
	// probe fails a deploy of a container that is working. Honoured here as
	// well as in the proxy registration, so the setting means the same thing
	// wherever the check happens.
	if p := d.cfg.Health().Port; p > 0 {
		healthPort = p
	}
	if useProxy || (server.Port == 0 && appPort > 0) {
		containerIP, err := d.remoteDocker.ContainerIP(ctx, host, containerName)
		if err != nil {
			// A missing address means the container is not up; its state and
			// logs say why, and they are the whole answer here.
			return d.withContainerDiagnostics(ctx, host, containerName, err)
		}
		healthcheckHost = containerIP
	} else if d.cfg.Health().Port == 0 {
		healthPort = server.Port
	}
	if err := d.healthCheck(ctx, host, healthcheckHost, healthPort, containerName, imageRef, useProxy); err != nil {
		return err
	}
	if useProxy {
		if err := d.updateStatus(deployment, state.StatusSwitchingTraffic); err != nil {
			return err
		}
		// kamal-proxy lives on the kamal docker network alongside the app
		// containers, so it can resolve their names via docker's embedded
		// DNS at TCP-connect time. Passing containerName here (instead of
		// the resolved IP at deploy time) means a bare docker restart that
		// reassigns the container's bridge IP — postgres OOM crashloop,
		// daemon restart, network recreation — self-heals on the next
		// request without a manual `qifa deploy`.
		if err := d.proxy.Deploy(ctx, host, proxy.Target{
			Service: d.cfg.Service,
			Host:    containerName,
			Port:    appPort,
		}); err != nil {
			return err
		}
	}
	if err := d.appendEvent(deployment.ID, host, role, "deployed", "host deployed successfully"); err != nil {
		return err
	}
	if sameVersion && previousContainer != containerName {
		// The same version again is not a rollback target distinct from the
		// one now serving, so it goes rather than taking a retained slot.
		return d.remoteDocker.StopAndRemove(ctx, host, previousContainer)
	}
	if err := d.cleanupPriorContainer(ctx, host, previousContainer, containerName); err != nil {
		return err
	}
	return nil
}

// alternateName is the second name a version's container can have: taken by
// a same-version redeploy while the canonical name is the one serving (see
// deployHost). Always derived from the canonical name, never by stripping a
// suffix, since a version may itself end in "-r".
func alternateName(canonical string) string {
	return canonical + "-r"
}

func serverUsesProxy(role string, server config.Server) bool {
	if server.Proxy != nil {
		return *server.Proxy
	}
	return role == "web"
}

func (d *Deployer) Rollback(ctx context.Context, version string) error {
	locker := lock.New(d.ssh, d.cfg.Service, d.uniqueHosts())
	if err := locker.Acquire(ctx, version); err != nil {
		return err
	}
	defer func() {
		if err := locker.Release(context.Background()); err != nil {
			d.log.Printf("warning: %v", err)
		}
	}()
	if err := hooks.Run(ctx, d.cfg.Hooks.PreRollback, nil); err != nil {
		return err
	}
	var prevVersion, prevImage string
	var err error
	if version == "" {
		prevVersion, prevImage, err = d.findPreviousVersion(ctx)
	} else {
		prevVersion, prevImage, err = d.findVersion(ctx, version)
	}
	if err != nil {
		return err
	}
	deployment := state.Deployment{
		ID:        deploymentID(prevVersion + "-rollback"),
		Service:   d.cfg.Service,
		Version:   prevVersion,
		Image:     prevImage,
		Status:    state.StatusRolledBack,
		StartedAt: time.Now().UTC(),
	}
	if err := d.store.AppendDeployment(deployment); err != nil {
		return err
	}

	envFile, err := secrets.Render(d.cfg.Env.Clear, d.cfg.Env.Secret, d.cfg.Env.SecretCommand)
	if err != nil {
		return err
	}
	for _, role := range orderedRoles(d.cfg.Servers) {
		server := d.cfg.Servers[role]
		for _, host := range server.Hosts {
			// The version's own container, when the host still has it, goes
			// back as it was: its env, command and mounts are what that
			// version ran with. Only when it is gone (pruned, removed) is one
			// created from the image, with the config as it is now.
			reuse, err := d.containerOfVersion(ctx, host, role, prevVersion)
			if err != nil {
				return err
			}
			if reuse == "" {
				d.log.Printf("no %s container of %s left on %s: creating one from %s with the current config", role, prevVersion, host, prevImage)
			}
			if err := d.deployHost(ctx, deployment, role, host, server, prevImage, envFile, false, reuse); err != nil {
				return err
			}
		}
	}
	if err := d.updateStatus(deployment, state.StatusRolledBack); err != nil {
		return err
	}
	d.log.Printf("rolled back to %s (%s)", prevVersion, prevImage)
	return nil
}

// containerOfVersion is the name of host's container of version for role,
// preferring a running one, or "" when it has none.
func (d *Deployer) containerOfVersion(ctx context.Context, host, role, version string) (string, error) {
	containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
	if err != nil {
		return "", err
	}
	name := ""
	for _, c := range containers {
		if c.Version != version {
			continue
		}
		if c.State == "running" || c.State == "restarting" {
			return c.Name, nil
		}
		if name == "" {
			name = c.Name
		}
	}
	return name, nil
}

// findVersion locates an existing labeled container with the given version on
// every host of every role. Returns the version+image if found on every host;
// errors if any host is missing a container with that version.
//
// A pulled image's version is "<digest>-<config>"; the digest part alone
// names it too, when only one version starts with it.
func (d *Deployer) findVersion(ctx context.Context, version string) (string, string, error) {
	version, err := d.expandVersion(ctx, version)
	if err != nil {
		return "", "", err
	}
	image := ""
	for _, role := range orderedRoles(d.cfg.Servers) {
		server := d.cfg.Servers[role]
		for _, host := range server.Hosts {
			containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
			if err != nil {
				return "", "", err
			}
			matched := false
			for _, c := range containers {
				if c.Version == version {
					if image == "" {
						image = c.Image
					}
					matched = true
					break
				}
			}
			if !matched {
				return "", "", fmt.Errorf("version %q not found for %s/%s on %s", version, d.cfg.Service, role, host)
			}
		}
	}
	if image == "" {
		return "", "", fmt.Errorf("version %q not found", version)
	}
	return version, image, nil
}

// expandVersion turns a version prefix ending at a "-" boundary ("1699d99cb4b9"
// for "1699d99cb4b9-3f2a1bc") into the one full version it names, when no
// container has exactly the version given. Several matches are an error that
// lists them.
func (d *Deployer) expandVersion(ctx context.Context, version string) (string, error) {
	matches := map[string]bool{}
	for _, role := range orderedRoles(d.cfg.Servers) {
		for _, host := range d.cfg.Servers[role].Hosts {
			containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
			if err != nil {
				return "", err
			}
			for _, c := range containers {
				if c.Version == version {
					return version, nil
				}
				if strings.HasPrefix(c.Version, version+"-") {
					matches[c.Version] = true
				}
			}
		}
	}
	switch len(matches) {
	case 0:
		return version, nil // findVersion reports it missing
	case 1:
		for v := range matches {
			return v, nil
		}
	}
	list := make([]string, 0, len(matches))
	for v := range matches {
		list = append(list, v)
	}
	sort.Strings(list)
	return "", fmt.Errorf("version %q matches %s: name one of them", version, strings.Join(list, ", "))
}

func (d *Deployer) findPreviousVersion(ctx context.Context) (string, string, error) {
	var best docker.ContainerInfo
	var found bool
	for _, role := range orderedRoles(d.cfg.Servers) {
		server := d.cfg.Servers[role]
		for _, host := range server.Hosts {
			containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
			if err != nil {
				return "", "", err
			}
			currentVersion := ""
			for _, c := range containers {
				if c.State == "running" || c.State == "restarting" {
					currentVersion = c.Version
					break
				}
			}
			for _, c := range containers {
				if c.Version == "" || c.Version == currentVersion {
					continue
				}
				if !found || c.CreatedAt.After(best.CreatedAt) {
					best = c
					found = true
				}
				break
			}
		}
	}
	if !found {
		return "", "", errors.New("no previous version found")
	}
	return best.Version, best.Image, nil
}

func (d *Deployer) Stop(ctx context.Context) error {
	for _, role := range orderedRoles(d.cfg.Servers) {
		server := d.cfg.Servers[role]
		for _, host := range server.Hosts {
			name, err := d.findRunningContainer(ctx, host, role)
			if err != nil {
				return err
			}
			if name == "" {
				continue
			}
			if err := d.remoteDocker.StopContainer(ctx, host, name); err != nil {
				return err
			}
			d.log.Printf("stopped %s on %s", name, host)
		}
	}
	return nil
}

func (d *Deployer) Start(ctx context.Context) error {
	for _, role := range orderedRoles(d.cfg.Servers) {
		server := d.cfg.Servers[role]
		useProxy := serverUsesProxy(role, server)
		appPort := d.appPort(role, server)
		for _, host := range server.Hosts {
			containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
			if err != nil {
				return err
			}
			if len(containers) == 0 {
				return fmt.Errorf("no container found for %s/%s on %s", d.cfg.Service, role, host)
			}
			// One already running is the one to keep. Otherwise the one that
			// stopped last is what was serving (after a rollback, that can be
			// older than the newest container); creation order is the fallback.
			top := containers[0]
			running := false
			for _, c := range containers {
				if c.State == "running" || c.State == "restarting" {
					top, running = c, true
					break
				}
			}
			if !running {
				names := make([]string, len(containers))
				for i, c := range containers {
					names[i] = c.Name
				}
				if last, err := d.remoteDocker.LastStopped(ctx, host, names); err == nil && last != "" {
					top.Name = last
				}
				if err := d.remoteDocker.StartContainer(ctx, host, top.Name); err != nil {
					return err
				}
				d.log.Printf("started %s on %s", top.Name, host)
			}
			if useProxy {
				if err := d.proxy.EnsureRunning(ctx, host); err != nil {
					return err
				}
				// Pass the container name so kamal-proxy resolves via
				// docker's embedded DNS — see Deploy for rationale.
				if err := d.proxy.Deploy(ctx, host, proxy.Target{Service: d.cfg.Service, Host: top.Name, Port: appPort}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ReregisterProxy re-registers every running proxied container with
// kamal-proxy, as Start does, without starting anything. kamal-proxy
// reads a route's TLS cert only when the route is deployed, so this is
// how a renewed cert gets served: the route is swapped in place without
// dropping a request, and a cert that fails to load leaves the old route
// serving. Returns how many routes it re-registered.
func (d *Deployer) ReregisterProxy(ctx context.Context) (int, error) {
	n := 0
	for _, role := range orderedRoles(d.cfg.Servers) {
		server := d.cfg.Servers[role]
		if !serverUsesProxy(role, server) {
			continue
		}
		appPort := d.appPort(role, server)
		for _, host := range server.Hosts {
			containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
			if err != nil {
				return n, err
			}
			// The running one, not the newest: a rollback restarts an older
			// container and leaves newer ones stopped.
			live := ""
			for _, c := range containers {
				if c.State == "running" {
					live = c.Name
					break
				}
			}
			if live == "" {
				d.log.Printf("no running %s/%s container on %s; not re-registered", d.cfg.Service, role, host)
				continue
			}
			if err := d.proxy.Deploy(ctx, host, proxy.Target{Service: d.cfg.Service, Host: live, Port: appPort}); err != nil {
				return n, err
			}
			d.log.Printf("re-registered %s on %s", live, host)
			n++
		}
	}
	return n, nil
}

func (d *Deployer) Restart(ctx context.Context) error {
	// Push any local file edits before bouncing the container so it picks
	// them up on the way back up. SyncFiles is a no-op when files: is empty.
	if err := d.SyncFiles(ctx); err != nil {
		return err
	}
	if err := d.Stop(ctx); err != nil {
		return err
	}
	return d.Start(ctx)
}

func (d *Deployer) Remove(ctx context.Context, purge bool) error {
	for _, host := range d.uniqueHosts() {
		anyProxy := false
		for _, role := range orderedRoles(d.cfg.Servers) {
			server := d.cfg.Servers[role]
			if serverUsesProxy(role, server) {
				anyProxy = true
				break
			}
		}
		if anyProxy {
			if err := d.proxy.Remove(ctx, host, d.cfg.Service); err != nil {
				d.log.Printf("proxy remove warning on %s: %v", host, err)
			}
		}
		for _, role := range orderedRoles(d.cfg.Servers) {
			containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
			if err != nil {
				return err
			}
			for _, c := range containers {
				if err := d.remoteDocker.StopAndRemove(ctx, host, c.Name); err != nil {
					return err
				}
			}
		}
		if err := d.remoteDocker.PruneDanglingImages(ctx, host, d.cfg.Service); err != nil {
			return err
		}
	}
	d.log.Printf("removed all containers for %s", d.cfg.Service)
	if purge {
		// Each container's env file stays in /tmp after it is removed, and
		// it holds the app's secrets.
		for _, host := range d.uniqueHosts() {
			var globs []string
			for _, role := range fleet.RolesOn(d.cfg.Servers, host) {
				globs = append(globs, "/tmp/"+shellQuoteB(d.cfg.Service+"-"+role+"-")+"*.env")
			}
			if len(globs) == 0 {
				continue
			}
			if _, err := d.ssh.Run(ctx, host, "rm -f "+strings.Join(globs, " ")); err != nil {
				return fmt.Errorf("%s: remove env files: %w", host, err)
			}
			d.log.Printf("%s: removed %s's env files", host, d.cfg.Service)
		}
	}
	return nil
}

// UseSSHUser switches the SSH account, for commands that need root on the
// hosts (setup), the same flag as in native mode.
func (d *Deployer) UseSSHUser(user string) {
	sshCfg := d.cfg.SSH
	sshCfg.User = user
	client := ssh.New(sshCfg)
	d.ssh = client
	d.remoteDocker = docker.NewRemote(client, d.stdout)
	d.proxy = proxy.New(client, d.cfg.ProxyRoute(), proxyBootFor(d.cfg))
}

// Setup prepares every host for deploys by deployUser, as root: Docker must
// be installed and running, and the deploy user in the docker group (the
// steps docs/deploying.md lists). Idempotent; prints only what it changed.
func (d *Deployer) Setup(ctx context.Context, deployUser string) error {
	if deployUser == "" {
		deployUser = d.cfg.SSH.User
	}
	if deployUser == "" || deployUser == "root" || strings.ContainsAny(deployUser, " '\"$`;") {
		return fmt.Errorf("setup needs the deploy user (ssh.user, or --deploy-user), not %q", deployUser)
	}
	script := fmt.Sprintf(`set -eu
deploy=%s
command -v docker >/dev/null 2>&1 || { echo "docker is required and qifa does not install it: install Docker Engine (https://docs.docker.com/engine/install/), then run qifa setup again" >&2; exit 1; }
docker info >/dev/null 2>&1 || { echo "the docker daemon is not running" >&2; exit 1; }
id "$deploy" >/dev/null 2>&1 || { echo "deploy user $deploy does not exist; create it first (docs/deploying.md)" >&2; exit 1; }
if ! id -nG "$deploy" | tr ' ' '\n' | grep -qx docker; then
  if command -v usermod >/dev/null 2>&1; then usermod -aG docker "$deploy"; else addgroup "$deploy" docker; fi
  echo "added $deploy to the docker group"
fi
`, shellQuoteB(deployUser))
	wrapped := fmt.Sprintf(`if [ "$(id -u)" = 0 ]; then sh -c %[1]s; else sudo -n sh -c %[1]s; fi`, shellQuoteB(script))
	for _, host := range d.uniqueHosts() {
		out, err := d.ssh.Run(ctx, host, wrapped)
		for _, line := range strings.Split(out, "\n") {
			if line != "" {
				d.log.Printf("setup %s: %s", host, line)
			}
		}
		if err != nil {
			return fmt.Errorf("setup on %s (needs root, or passwordless sudo — try --ssh-user root): %w", host, err)
		}
	}
	d.log.Printf("setup complete; deploy with `qifa deploy` as %s", deployUser)
	return nil
}

func (d *Deployer) prepareImage(ctx context.Context, deployment state.Deployment, imageRef string) error {
	switch {
	case d.cfg.Builder == nil, d.cfg.Builder.IsPerTarget():
		return nil
	case d.cfg.Builder.IsLocal():
		if docker.IsMultiPlatform(d.cfg.Builder.Platform) {
			// buildx --push is one shot: build all platforms, push manifest list.
			if err := d.updateStatus(deployment, state.StatusPushing); err != nil {
				return err
			}
			return d.localDocker.BuildxPush(ctx, d.cfg, imageRef)
		}
		if err := d.localDocker.Build(ctx, d.cfg, imageRef); err != nil {
			return err
		}
		if err := d.updateStatus(deployment, state.StatusPushing); err != nil {
			return err
		}
		return d.localDocker.Push(ctx, d.cfg.Registry, imageRef)
	default: // remote builder
		if err := d.remoteDocker.EnsureDocker(ctx, d.cfg.Builder.Host); err != nil {
			return err
		}
		if docker.IsMultiPlatform(d.cfg.Builder.Platform) {
			dockerConfigDir, err := registry.Login(ctx, d.ssh, d.cfg.Registry, d.cfg.Builder.Host)
			if err != nil {
				return err
			}
			if err := d.updateStatus(deployment, state.StatusPushing); err != nil {
				return err
			}
			return d.remoteDocker.BuildxPush(ctx, d.cfg.Builder.Host, d.cfg, dockerConfigDir, imageRef)
		}
		if err := d.remoteDocker.Build(ctx, d.cfg.Builder.Host, d.cfg, imageRef); err != nil {
			return err
		}
		dockerConfigDir, err := registry.Login(ctx, d.ssh, d.cfg.Registry, d.cfg.Builder.Host)
		if err != nil {
			return err
		}
		if err := d.updateStatus(deployment, state.StatusPushing); err != nil {
			return err
		}
		return d.remoteDocker.Push(ctx, d.cfg.Builder.Host, dockerConfigDir, imageRef)
	}
}

func (d *Deployer) resolveImage(ctx context.Context) (imageRef, version string, err error) {
	if d.cfg.Builder != nil {
		v, err := resolveVersion(d.version, d.allowDirty)
		if err != nil {
			return "", "", err
		}
		return fmt.Sprintf("%s:%s", d.cfg.Image, v), v, nil
	}
	if _, err := config.ParseImageVersion(d.cfg.Image); err != nil {
		return "", "", err
	}
	hosts := d.uniqueHosts()
	if len(hosts) == 0 {
		return "", "", errors.New("no hosts configured")
	}
	if d.cfg.IsLocalSource() {
		// Image is produced out-of-band (e.g. by CI) and must already exist on
		// every target. Verify presence up front so we fail before mutating any
		// host, then deploy by the pinned tag — no pull, no digest resolution.
		for _, host := range hosts {
			if err := d.remoteDocker.EnsureDocker(ctx, host); err != nil {
				return "", "", err
			}
			ok, err := d.remoteDocker.ImageExists(ctx, host, d.cfg.Image)
			if err != nil {
				return "", "", err
			}
			if !ok {
				return "", "", fmt.Errorf("source: local — image %q not found on host %s (build or load it out-of-band, e.g. via CI, before deploying)", d.cfg.Image, host)
			}
		}
		v, err := config.ParseImageVersion(d.cfg.Image)
		if err != nil {
			return "", "", err
		}
		return d.cfg.Image, v + "-" + configFingerprint(d.cfg), nil
	}
	first := hosts[0]
	if err := d.remoteDocker.EnsureDocker(ctx, first); err != nil {
		return "", "", err
	}
	dockerConfigDir := ""
	if d.cfg.Registry.Enabled() {
		dockerConfigDir, err = registry.Login(ctx, d.ssh, d.cfg.Registry, first)
		if err != nil {
			return "", "", err
		}
	}
	// A digest-pinned config image needs no resolution at all, and a present
	// one under pull_policy: missing can be read locally. Otherwise the tag
	// has to be resolved against the registry, which is what the pull does.
	if err := d.pullImage(ctx, first, dockerConfigDir, d.cfg.Image); err != nil {
		return "", "", err
	}
	digest, err := d.remoteDocker.ImageDigest(ctx, first, d.cfg.Image)
	if err != nil {
		return "", "", err
	}
	repo := config.ImageRepo(d.cfg.Image)
	return repo + "@" + digest, shortDigest(digest) + "-" + configFingerprint(d.cfg), nil
}

// configFingerprint is a short hash of the settings that shape the
// containers a deploy starts: each role's server settings (but not its host
// list) and the env, as written in the config, plus the network they join.
// It is part of a pulled or local image's version, so a change to the
// config alone is a new version: the container it replaces stays as a
// rollback target instead of being replaced in place. Secret values are not
// in the config and are not hashed; secret names and secret_command are.
func configFingerprint(cfg *config.Config) string {
	servers := map[string]config.Server{}
	for role, s := range cfg.Servers {
		s.Hosts = nil
		servers[role] = s
	}
	b, err := json.Marshal(struct {
		Servers map[string]config.Server
		Env     config.Env
		Network string
	}{servers, cfg.Env, cfg.ProxyBoot.Network})
	if err != nil {
		// Only unmarshalable types fail, and the config has none.
		panic(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:7]
}

// pullImage fetches imageRef on host unless the host already has it and the
// configured policy allows using what is there.
//
// The default (pull_policy: always) still skips the pull for a digest-pinned
// reference that is present: a digest addresses exact content, so a pull can
// only cost a registry round trip — and fail the deploy when the link to the
// registry is down even though the right image is already on the host. Since
// external images are resolved to repo@digest before the rollout, that covers
// every per-host pull of an unchanged image.
//
// pull_policy: missing extends the same skip to tags, at the cost of never
// noticing that a moving tag now points somewhere else.
//
// Reconcile sets preferLocalImages to get that same behaviour regardless of
// policy, for two reasons. A loop that runs every few minutes would otherwise
// spend a registry round trip per app per tick, and fail whenever the link to
// the registry is down — while the correct image sits on the host. And it must
// not chase a moving tag: reconciling to whatever :latest points at right now
// would silently upgrade an app that nobody committed a change to, which is
// the opposite of converging on what the repository says.
func (d *Deployer) pullImage(ctx context.Context, host, dockerConfigDir, imageRef string) error {
	if d.preferLocalImages || d.cfg.SkipPullIfPresent(imageRef) {
		exists, err := d.remoteDocker.ImageExists(ctx, host, imageRef)
		if err != nil {
			return err
		}
		if exists {
			d.log.Printf("%s already present on %s — skipping pull", imageRef, host)
			return nil
		}
	}
	return d.remoteDocker.Pull(ctx, host, dockerConfigDir, imageRef)
}

func shortDigest(digest string) string {
	if i := strings.Index(digest, ":"); i >= 0 {
		digest = digest[i+1:]
	}
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

func (d *Deployer) Status(ctx context.Context, out io.Writer) error {
	deployments, events, err := d.store.Snapshot()
	if err != nil {
		return err
	}
	fleet.WriteHistory(out, deployments, events, 10)
	for _, host := range fleet.Hosts(d.cfg.Servers) {
		fleet.WriteHostStatus(out, d.hostStatus(ctx, host))
	}
	return nil
}

// StatusReport is Status as data, for `qifa status --json`.
func (d *Deployer) StatusReport(ctx context.Context) (fleet.Report, error) {
	deployments, events, err := d.store.Snapshot()
	if err != nil {
		return fleet.Report{}, err
	}
	r := fleet.NewReport(d.cfg.Service, "docker", deployments, events, 20)
	r.Hosts = fleet.CollectHosts(ctx, fleet.Hosts(d.cfg.Servers), d.hostStatus)
	return r, nil
}

// hostStatus describes one host in the layout native mode uses too: each
// role's running container, the versions its labelled containers cover
// (newest first), the one a rollback would pick, and the proxy route.
func (d *Deployer) hostStatus(ctx context.Context, host string) fleet.HostStatus {
	h := fleet.HostStatus{Host: host}
	seen := map[string]bool{}
	routed := false
	for _, role := range fleet.RolesOn(d.cfg.Servers, host) {
		containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
		if err != nil {
			h.Err = err
			return h
		}
		rs := fleet.RoleStatus{Role: role}
		for _, c := range containers {
			if rs.Version == "" && (c.State == "running" || c.State == "restarting") {
				rs.Version, rs.State, rs.Name = c.Version, c.State, c.Name
			}
		}
		for _, c := range containers {
			if c.Version != "" && !seen[c.Version] {
				seen[c.Version] = true
				h.Versions = append(h.Versions, fleet.Version{Version: c.Version})
			}
			if h.Rollback == "" && c.Version != "" && c.Version != rs.Version && rs.Version != "" {
				h.Rollback = c.Version
			}
		}
		h.Roles = append(h.Roles, rs)
		routed = routed || serverUsesProxy(role, d.cfg.Servers[role])
	}
	if routed {
		reg, ok, err := d.proxy.Registered(ctx, host, d.cfg.Service)
		switch {
		case err != nil:
			h.Route = "ERROR kamal-proxy: " + err.Error()
		case !ok:
			h.Route = "(not registered — `qifa deploy` registers it)"
		default:
			from := reg.Host
			if from == "" {
				from = "*"
			}
			h.Route = fmt.Sprintf("%s -> %s (%s)", from, reg.Target, reg.State)
		}
	}
	return h
}

// Backup runs cfg.Backup.Command inside the running app container, copies
// the produced artifact back to ./backups/<service>/, and applies retention.
//
// For multi-host services it picks the first running container — backups
// usually want to run against the host that holds the canonical state
// (typically the one with the bind-mount volume), and most stateful apps
// only run on a single host anyway. To back up state on a specific host,
// run qifa from a config narrowed to that host.
func (d *Deployer) Backup(ctx context.Context) error {
	if d.cfg.Backup == nil {
		return errors.New("config.backup is not set in qifa.yaml")
	}
	host, container, version, err := d.firstRunning(ctx)
	if err != nil {
		return err
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	tmpl := d.cfg.Backup.ArtifactName
	if strings.TrimSpace(tmpl) == "" {
		ext := ""
		if i := strings.LastIndex(d.cfg.Backup.Artifact, "."); i >= 0 {
			ext = d.cfg.Backup.Artifact[i:]
		}
		tmpl = "${SERVICE}-${VERSION}-${STAMP}" + ext
	}
	expand := func(s string) string {
		s = strings.ReplaceAll(s, "${SERVICE}", d.cfg.Service)
		s = strings.ReplaceAll(s, "${VERSION}", version)
		s = strings.ReplaceAll(s, "${STAMP}", stamp)
		return s
	}
	artifactName := expand(tmpl)
	command := expand(d.cfg.Backup.Command)
	artifact := expand(d.cfg.Backup.Artifact)
	hostTmp := fmt.Sprintf("/tmp/qifa-backup-%s-%s", d.cfg.Service, stamp)
	// BACKUP_DIR env var overrides the default ./backups/<service>/ — useful
	// for Make-based wrappers and for off-host destinations like NFS mounts.
	backupDir := os.Getenv("BACKUP_DIR")
	if backupDir == "" {
		backupDir = filepath.Join("backups", d.cfg.Service)
	}
	localPath := filepath.Join(backupDir, artifactName)

	mode := d.cfg.Backup.Mode
	if mode == "" {
		mode = "container"
	}
	switch mode {
	case "container":
		d.log.Printf("backup: running command in %s on %s", container, host)
		execArgs := []string{"docker", "exec"}
		if d.cfg.Backup.User != "" {
			execArgs = append(execArgs, "--user", shellQuoteB(d.cfg.Backup.User))
		}
		if d.cfg.Backup.Workdir != "" {
			execArgs = append(execArgs, "--workdir", shellQuoteB(d.cfg.Backup.Workdir))
		}
		execArgs = append(execArgs, shellQuoteB(container), "sh", "-c", shellQuoteB(command))
		if _, err := d.ssh.Run(ctx, host, strings.Join(execArgs, " ")); err != nil {
			return fmt.Errorf("backup command failed: %w", err)
		}
		d.log.Printf("backup: copying %s out of %s -> %s on %s", artifact, container, hostTmp, host)
		if _, err := d.ssh.Run(ctx, host, fmt.Sprintf("docker cp %s:%s %s",
			shellQuoteB(container), shellQuoteB(artifact), shellQuoteB(hostTmp))); err != nil {
			return fmt.Errorf("docker cp failed: %w", err)
		}
		_, _ = d.ssh.Run(ctx, host, fmt.Sprintf("docker exec %s rm -f %s",
			shellQuoteB(container), shellQuoteB(artifact)))
	case "host":
		d.log.Printf("backup: running command on %s (host mode)", host)
		if _, err := d.ssh.Run(ctx, host, command); err != nil {
			return fmt.Errorf("backup command failed: %w", err)
		}
		// In host mode, artifact IS the host path — just rename to the
		// canonical hostTmp so the download step is the same code path.
		if _, err := d.ssh.Run(ctx, host, fmt.Sprintf("mv %s %s", shellQuoteB(artifact), shellQuoteB(hostTmp))); err != nil {
			return fmt.Errorf("staging artifact failed: %w", err)
		}
	}

	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return err
	}
	f, err := os.Create(localPath)
	if err != nil {
		return err
	}
	d.log.Printf("backup: downloading %s -> %s", hostTmp, localPath)
	if err := d.ssh.Download(ctx, host, hostTmp, f); err != nil {
		f.Close()
		_ = os.Remove(localPath)
		return fmt.Errorf("download failed: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, _ = d.ssh.Run(ctx, host, "rm -f "+shellQuoteB(hostTmp))

	if d.cfg.Backup.Retain > 0 {
		if err := pruneBackups(filepath.Dir(localPath), d.cfg.Backup.Retain); err != nil {
			d.log.Printf("backup: retention prune warning: %v", err)
		}
	}

	info, err := os.Stat(localPath)
	if err == nil {
		d.log.Printf("backup complete: %s (%d bytes)", localPath, info.Size())
	}
	return nil
}

// SyncFiles pushes every cfg.Files entry to every unique target host. Idempotent
// — no diff today (always uploads), small files so it doesn't matter. Local
// file is the source of truth; hand-edits on the host are overwritten.
func (d *Deployer) SyncFiles(ctx context.Context) error {
	if len(d.cfg.Files) == 0 {
		return nil
	}
	hosts := d.uniqueHosts()
	if len(hosts) == 0 {
		return errors.New("no hosts configured for files sync")
	}
	for _, f := range d.cfg.Files {
		data, err := os.ReadFile(f.Src)
		if err != nil {
			return fmt.Errorf("read %s: %w", f.Src, err)
		}
		mode := f.Mode
		if mode == 0 {
			mode = 0o644
		}
		for _, host := range hosts {
			d.log.Printf("sync: %s -> %s:%s (%d bytes)", f.Src, host, f.Dest, len(data))
			if err := d.ssh.Upload(ctx, host, f.Dest, data, os.FileMode(mode)); err != nil {
				return fmt.Errorf("upload %s to %s:%s: %w", f.Src, host, f.Dest, err)
			}
		}
	}
	return nil
}

// EnvDiff compares the env this deployer would render right now against the
// env file each running container was actually started with. A deploy takes
// the environment from whoever ran it, so the live env can be one person's
// stale secrets file; this makes that visible before the next deploy bakes it
// in, and after one confirms what shipped.
//
// Only key names are printed. A value that differs is reported as differing
// and never shown — the whole point of the file is that its contents are
// secret.
func (d *Deployer) EnvDiff(ctx context.Context, out io.Writer) error {
	rendered, err := secrets.Render(d.cfg.Env.Clear, d.cfg.Env.Secret, d.cfg.Env.SecretCommand)
	if err != nil {
		return err
	}
	desired := parseEnvFile(rendered)

	drift := false
	for _, role := range orderedRoles(d.cfg.Servers) {
		for _, host := range d.cfg.Servers[role].Hosts {
			container, err := d.findRunningContainer(ctx, host, role)
			if err != nil {
				return err
			}
			if container == "" {
				fmt.Fprintf(out, "%s %s: no running container\n", role, host)
				continue
			}
			remotePath := fmt.Sprintf("/tmp/%s.env", container)
			contents, err := d.ssh.Run(ctx, host, "cat "+shellQuoteB(remotePath))
			if err != nil {
				fmt.Fprintf(out, "%s %s %s: cannot read %s: %v\n", role, host, container, remotePath, err)
				drift = true
				continue
			}
			live := parseEnvFile([]byte(contents))
			lines := diffEnv(desired, live)
			fmt.Fprintf(out, "%s %s %s:\n", role, host, container)
			if len(lines) == 0 {
				fmt.Fprintf(out, "  in sync (%d keys)\n", len(desired))
				continue
			}
			drift = true
			for _, line := range lines {
				fmt.Fprintf(out, "  %s\n", line)
			}
		}
	}
	if drift {
		// Only a fresh `docker run` picks up a new env file: --env-file is read
		// once, at create time, so `qifa restart` keeps the old environment.
		fmt.Fprintln(out, "\nrun `qifa deploy` to apply the config's env (a restart keeps the container's existing env)")
	}
	return nil
}

// diffEnv describes how live differs from desired, one line per key, sorted.
func diffEnv(desired, live map[string]string) []string {
	return fleet.DiffEnv(desired, live)
}

// parseEnvFile reads the KEY=VALUE form secrets.Render writes and docker's
// --env-file consumes.
func parseEnvFile(data []byte) map[string]string {
	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		eq := strings.Index(line, "=")
		if eq <= 0 {
			continue
		}
		values[line[:eq]] = line[eq+1:]
	}
	return values
}

// Restore is the symmetric inverse of Backup. It uploads localPath to the
// target host (or into the running container, depending on cfg.Restore.Mode),
// then runs cfg.Restore.Command with ${ARTIFACT} pointing at the staged
// path. No auto-stop / auto-snapshot — operators wrap qifa restore in
// shell logic if their app needs the safety dance (see gitea-restore.sh).
func (d *Deployer) Restore(ctx context.Context, localPath string) error {
	if d.cfg.Restore == nil {
		return errors.New("config.restore is not set in qifa.yaml")
	}
	host, container, _, err := d.firstRunning(ctx)
	if err != nil {
		return err
	}
	mode := d.cfg.Restore.Mode
	if mode == "" {
		mode = "container"
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	artifact := d.cfg.Restore.Artifact
	if strings.TrimSpace(artifact) == "" {
		artifact = fmt.Sprintf("/tmp/qifa-restore-%s-%s%s", d.cfg.Service, stamp, filepath.Ext(localPath))
	}
	hostStage := fmt.Sprintf("/tmp/qifa-restore-%s-%s%s", d.cfg.Service, stamp, filepath.Ext(localPath))

	data, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	d.log.Printf("restore: uploading %s -> %s on %s (%d bytes)", localPath, hostStage, host, len(data))
	if err := d.ssh.Upload(ctx, host, hostStage, data, 0o600); err != nil {
		return err
	}
	expand := func(s string) string {
		s = strings.ReplaceAll(s, "${SERVICE}", d.cfg.Service)
		s = strings.ReplaceAll(s, "${ARTIFACT}", artifact)
		return s
	}
	command := expand(d.cfg.Restore.Command)

	switch mode {
	case "container":
		d.log.Printf("restore: copying %s -> %s:%s", hostStage, container, artifact)
		if _, err := d.ssh.Run(ctx, host, fmt.Sprintf("docker cp %s %s:%s",
			shellQuoteB(hostStage), shellQuoteB(container), shellQuoteB(artifact))); err != nil {
			return fmt.Errorf("docker cp into container failed: %w", err)
		}
		d.log.Printf("restore: running command in %s", container)
		execArgs := []string{"docker", "exec"}
		if d.cfg.Restore.User != "" {
			execArgs = append(execArgs, "--user", shellQuoteB(d.cfg.Restore.User))
		}
		if d.cfg.Restore.Workdir != "" {
			execArgs = append(execArgs, "--workdir", shellQuoteB(d.cfg.Restore.Workdir))
		}
		execArgs = append(execArgs, shellQuoteB(container), "sh", "-c", shellQuoteB(command))
		if _, err := d.ssh.Run(ctx, host, strings.Join(execArgs, " ")); err != nil {
			return fmt.Errorf("restore command failed: %w", err)
		}
		_, _ = d.ssh.Run(ctx, host, fmt.Sprintf("docker exec %s rm -f %s",
			shellQuoteB(container), shellQuoteB(artifact)))
	case "host":
		// In host mode the staged file IS the artifact. Move to the
		// configured artifact path if the user picked one.
		if artifact != hostStage {
			if _, err := d.ssh.Run(ctx, host, fmt.Sprintf("mv %s %s",
				shellQuoteB(hostStage), shellQuoteB(artifact))); err != nil {
				return fmt.Errorf("staging artifact failed: %w", err)
			}
		}
		d.log.Printf("restore: running command on %s (host mode)", host)
		if _, err := d.ssh.Run(ctx, host, command); err != nil {
			return fmt.Errorf("restore command failed: %w", err)
		}
	}
	_, _ = d.ssh.Run(ctx, host, "rm -f "+shellQuoteB(hostStage)+" "+shellQuoteB(artifact))
	d.log.Printf("restore complete: %s applied", localPath)
	return nil
}

// firstRunning returns one running container's host, name, and version.
// Used by Backup to pick a single target across multi-host roles.
func (d *Deployer) firstRunning(ctx context.Context) (host, name, version string, err error) {
	for _, role := range orderedRoles(d.cfg.Servers) {
		for _, h := range d.cfg.Servers[role].Hosts {
			containers, lerr := d.remoteDocker.ListContainersByService(ctx, h, d.cfg.Service, role)
			if lerr != nil {
				return "", "", "", lerr
			}
			for _, c := range containers {
				if c.State == "running" || c.State == "restarting" {
					return h, c.Name, c.Version, nil
				}
			}
		}
	}
	return "", "", "", fmt.Errorf("no running container found for service %s", d.cfg.Service)
}

// pruneBackups deletes older files in dir, keeping only the most recent
// retain entries by mtime.
func pruneBackups(dir string, retain int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	type fileInfo struct {
		name  string
		mtime time.Time
	}
	files := make([]fileInfo, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, fileInfo{name: e.Name(), mtime: info.ModTime()})
	}
	if len(files) <= retain {
		return nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mtime.After(files[j].mtime) })
	var firstErr error
	for _, f := range files[retain:] {
		if err := os.Remove(filepath.Join(dir, f.name)); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func shellQuoteB(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// ProxyBoot starts the kamal-proxy container on every host listed in
// proxy_boot.hosts. Idempotent: hosts that already have it skip.
func (d *Deployer) ProxyBoot(ctx context.Context) error {
	if len(d.proxy.Hosts()) == 0 {
		return errors.New("no host to boot kamal-proxy on: no role uses the proxy and config.proxy_boot.hosts is empty")
	}
	if err := d.pullProxyImage(ctx, false); err != nil {
		return err
	}
	return d.proxy.Boot(ctx)
}

// proxyBootFor is the config's proxy_boot, with hosts defaulted to those of
// the proxied roles when it lists none: kamal-proxy has to run on every host
// that serves a proxied role, since it reaches the app containers over that
// host's docker network, so those are the hosts to boot it on unless the
// operator says otherwise.
func proxyBootFor(cfg *config.Config) config.ProxyBoot {
	boot := cfg.ProxyBoot
	if len(boot.Hosts) > 0 {
		return boot
	}
	seen := map[string]bool{}
	for _, role := range orderedRoles(cfg.Servers) {
		server := cfg.Servers[role]
		if !serverUsesProxy(role, server) {
			continue
		}
		for _, host := range server.Hosts {
			if !seen[host] {
				seen[host] = true
				boot.Hosts = append(boot.Hosts, host)
			}
		}
	}
	return boot
}

// ProxyHosts are the hosts kamal-proxy runs on for a Docker config:
// proxy_boot.hosts, or the proxied roles' hosts when it lists none.
func ProxyHosts(cfg *config.Config) []string { return proxyBootFor(cfg).Hosts }

// autoBootsProxy reports whether a deploy boots kamal-proxy on a host that
// lacks it: only for a config that asks for routing by naming a host in its
// proxy: block. Booting takes ports 80 and 443 on the host, which a role
// that is proxied only by being called "web" never asked for.
func (d *Deployer) autoBootsProxy() bool {
	route := d.cfg.ProxyRoute()
	return route.Host != "" || len(route.Hosts) > 0
}

// ensureProxy checks that kamal-proxy runs on host and, where the config
// asks for routing (autoBootsProxy), boots it there if it does not — the
// same boot as `qifa proxy boot`, image pull included. An existing proxy is
// never touched: changing one is `qifa proxy upgrade`'s job.
func (d *Deployer) ensureProxy(ctx context.Context, host string) error {
	err := d.proxy.EnsureRunning(ctx, host)
	if err == nil || !errors.Is(err, proxy.ErrNotRunning) || !d.autoBootsProxy() {
		return err
	}
	d.log.Printf("kamal-proxy is not running on %s; booting it", host)
	image := d.proxy.Image()
	exists, err := d.remoteDocker.ImageExists(ctx, host, image)
	if err != nil {
		return err
	}
	if !exists {
		if err := d.remoteDocker.Pull(ctx, host, "", image); err != nil {
			return err
		}
	}
	return d.proxy.BootOn(ctx, host)
}

// pullProxyImage fetches the kamal-proxy image on every proxy host before the
// boot command runs. `docker run` would pull it anyway, but buffered and
// silently: a proxy boot that is really a stalled 200 MB pull looks like a
// hang, and when it fails the operator gets an exit status with no output.
// Pulling first means live progress, retries, and a diagnosed error.
func (d *Deployer) pullProxyImage(ctx context.Context, force bool) error {
	image := d.proxy.Image()
	for _, host := range d.proxy.Hosts() {
		if err := d.remoteDocker.EnsureDocker(ctx, host); err != nil {
			return err
		}
		if !force {
			exists, err := d.remoteDocker.ImageExists(ctx, host, image)
			if err != nil {
				return err
			}
			if exists {
				continue
			}
		}
		if err := d.remoteDocker.Pull(ctx, host, "", image); err != nil {
			return err
		}
	}
	return nil
}

func (d *Deployer) ProxyStart(ctx context.Context) error   { return d.proxy.Start(ctx) }
func (d *Deployer) ProxyStop(ctx context.Context) error    { return d.proxy.StopProxy(ctx) }
func (d *Deployer) ProxyRestart(ctx context.Context) error { return d.proxy.Restart(ctx) }
func (d *Deployer) ProxyUpgrade(ctx context.Context) error {
	// An upgrade exists to pick up a new proxy build, so always re-pull —
	// otherwise a moving tag (:latest) would silently re-run the old image.
	if err := d.pullProxyImage(ctx, true); err != nil {
		return err
	}
	return d.proxy.Upgrade(ctx)
}
func (d *Deployer) ProxyRemove(ctx context.Context, purge bool) error {
	return d.proxy.RemoveProxy(ctx, purge)
}
func (d *Deployer) ProxyLogs(ctx context.Context, lines int, follow bool) error {
	return d.proxy.Logs(ctx, lines, follow, d.stdout)
}
func (d *Deployer) ProxyDetails(ctx context.Context) error {
	return d.proxy.Details(ctx, d.stdout)
}

// Maintenance puts the service into maintenance mode on every host where the
// proxy is running. kamal-proxy returns `message` for incoming requests and
// drains in-flight requests over drainTimeout. Use Live to come back.
func (d *Deployer) Maintenance(ctx context.Context, message string, drainTimeout time.Duration) error {
	for _, host := range d.proxyHosts() {
		if err := d.proxy.EnsureRunning(ctx, host); err != nil {
			return err
		}
		if err := d.proxy.Stop(ctx, host, d.cfg.Service, message, drainTimeout); err != nil {
			return err
		}
		d.log.Printf("maintenance enabled for %s on %s", d.cfg.Service, host)
	}
	return nil
}

// Live takes the service out of maintenance mode (kamal-proxy resume) on every
// host where the proxy is running.
func (d *Deployer) Live(ctx context.Context) error {
	for _, host := range d.proxyHosts() {
		if err := d.proxy.Resume(ctx, host, d.cfg.Service); err != nil {
			return err
		}
		d.log.Printf("live: %s on %s", d.cfg.Service, host)
	}
	return nil
}

// proxyHosts returns the unique set of hosts where any role uses the proxy.
func (d *Deployer) proxyHosts() []string {
	seen := map[string]struct{}{}
	var hosts []string
	for _, role := range orderedRoles(d.cfg.Servers) {
		server := d.cfg.Servers[role]
		if !serverUsesProxy(role, server) {
			continue
		}
		for _, host := range server.Hosts {
			if _, ok := seen[host]; ok {
				continue
			}
			seen[host] = struct{}{}
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// Plan prints what Deploy would do without performing any mutating operations.
// Read-only Docker queries (e.g. find currently running container) are
// allowed so the plan reflects actual current state.
func (d *Deployer) Plan(ctx context.Context, out io.Writer) error {
	fmt.Fprintf(out, "Plan for service=%s\n", d.cfg.Service)

	var version string
	if d.cfg.Builder != nil {
		var err error
		version, err = resolveVersion(d.version, d.allowDirty)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "  Image:    %s:%s (built)\n", d.cfg.Image, version)
	} else {
		tag, err := config.ParseImageVersion(d.cfg.Image)
		if err != nil {
			return err
		}
		version = tag
		fmt.Fprintf(out, "  Image:    %s (external; digest resolved at deploy time)\n", d.cfg.Image)
	}

	switch {
	case d.cfg.Builder == nil:
		fmt.Fprintln(out, "  Builder:  none (pull only)")
	case d.cfg.Builder.IsPerTarget():
		fmt.Fprintln(out, "  Builder:  per_target (build on each host)")
	case d.cfg.Builder.IsLocal():
		if docker.IsMultiPlatform(d.cfg.Builder.Platform) {
			fmt.Fprintf(out, "  Builder:  local buildx --push (%s)\n", d.cfg.Builder.Platform)
		} else {
			fmt.Fprintln(out, "  Builder:  local (build + push)")
		}
	default:
		fmt.Fprintf(out, "  Builder:  remote on %s (build + push)\n", d.cfg.Builder.Host)
	}

	hosts := d.uniqueHosts()
	fmt.Fprintf(out, "  Lock:     would acquire on %v\n", hosts)
	fmt.Fprintf(out, "  Sweep:    would remove orphan running labeled containers\n")

	batchSize := 1
	if d.cfg.Rollout.BatchSize != nil {
		batchSize = *d.cfg.Rollout.BatchSize
	}
	for _, role := range orderedRoles(d.cfg.Servers) {
		server := d.cfg.Servers[role]
		useProxy := serverUsesProxy(role, server)
		bs := batchSize
		if bs <= 0 || bs > len(server.Hosts) {
			bs = len(server.Hosts)
		}
		fmt.Fprintf(out, "\n  Role %s  (proxy=%t, batch_size=%d, hosts=%d):\n", role, useProxy, bs, len(server.Hosts))
		for i := 0; i < len(server.Hosts); i += bs {
			end := i + bs
			if end > len(server.Hosts) {
				end = len(server.Hosts)
			}
			fmt.Fprintf(out, "    Batch %d %v:\n", i/bs+1, server.Hosts[i:end])
			for _, host := range server.Hosts[i:end] {
				current, err := d.findRunningContainer(ctx, host, role)
				if err != nil {
					fmt.Fprintf(out, "      %s: ERROR %v\n", host, err)
					continue
				}
				steps := []string{}
				if d.cfg.Builder.IsPerTarget() {
					steps = append(steps, "build")
				} else if d.cfg.IsLocalSource() {
					steps = append(steps, "use local image")
				} else if d.cfg.Builder == nil || d.cfg.Registry.Enabled() {
					steps = append(steps, "pull")
				}
				steps = append(steps, "run "+d.containerName(role, version))
				if current != "" {
					steps = append(steps, "stop previous "+current)
				}
				fmt.Fprintf(out, "      %s: %s\n", host, strings.Join(steps, " → "))
			}
		}
	}

	retain := d.cfg.Retain()
	if retain <= 0 {
		retain = 5
	}
	fmt.Fprintf(out, "\n  Prune:    keep last %d stopped per role; remove dangling images\n", retain)
	fmt.Fprintf(out, "  Lock:     would release on %v\n", hosts)
	return nil
}

// LockStatus prints the lock holder per host (or "(free)" if not locked).
func (d *Deployer) LockStatus(ctx context.Context, out io.Writer) error {
	status, err := lock.New(d.ssh, d.cfg.Service, d.uniqueHosts()).Status(ctx)
	if err != nil {
		return err
	}
	fleet.WriteLockStatus(out, d.uniqueHosts(), status)
	return nil
}

// LockRelease forcibly clears the deploy lock on every configured host.
// For recovery from a deploy that crashed without releasing.
func (d *Deployer) LockRelease(ctx context.Context) error {
	locker := lock.New(d.ssh, d.cfg.Service, d.uniqueHosts())
	return locker.ForceRelease(ctx)
}

// ListContainers prints labeled containers per role/host with their state and
// version, sorted most-recent first. Useful for finding rollback targets.
func (d *Deployer) ListContainers(ctx context.Context, out io.Writer) error {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ROLE\tHOST\tVERSION\tSTATE\tCREATED\tCONTAINER")
	for _, role := range orderedRoles(d.cfg.Servers) {
		for _, host := range d.cfg.Servers[role].Hosts {
			containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
			if err != nil {
				fmt.Fprintf(tw, "%s\t%s\tERROR\t-\t-\t%v\n", role, host, err)
				continue
			}
			if len(containers) == 0 {
				fmt.Fprintf(tw, "%s\t%s\t-\t-\t-\t(no containers)\n", role, host)
				continue
			}
			for _, c := range containers {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
					role, host, c.Version, c.State,
					c.CreatedAt.Format(time.RFC3339), c.Name)
			}
		}
	}
	return tw.Flush()
}

func (d *Deployer) Logs(ctx context.Context, lines int, follow bool, out io.Writer) error {
	type target struct{ host, role, name string }
	var targets []target
	for _, role := range orderedRoles(d.cfg.Servers) {
		for _, host := range d.cfg.Servers[role].Hosts {
			name, err := d.findRunningContainer(ctx, host, role)
			if err != nil {
				return err
			}
			if name != "" {
				targets = append(targets, target{host, role, name})
			}
		}
	}
	if len(targets) == 0 {
		return errors.New("no running container found")
	}
	if len(targets) == 1 {
		t := targets[0]
		if !follow && lines == 200 {
			// Preserve the legacy one-shot path that buffers + trims.
			logOutput, err := d.remoteDocker.Logs(ctx, t.host, t.name)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(out, logOutput)
			return err
		}
		return d.remoteDocker.LogsStream(ctx, t.host, t.name, lines, follow, out)
	}
	// Several containers: every line says where it came from, as in native
	// mode; following streams them all at once.
	var mu sync.Mutex
	stream := func(t target) error {
		w := &fleet.PrefixWriter{Prefix: t.host + " " + t.role + " | ", Out: out, Mu: &mu}
		err := d.remoteDocker.LogsStream(ctx, t.host, t.name, lines, follow, w)
		w.Flush()
		if err != nil {
			return fmt.Errorf("%s %s: %w", t.host, t.role, err)
		}
		return nil
	}
	if !follow {
		for _, t := range targets {
			if err := stream(t); err != nil {
				return err
			}
		}
		return nil
	}
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Go(func() { errs[i] = stream(t) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (d *Deployer) Exec(ctx context.Context, command string, out io.Writer) error {
	host, container, err := d.defaultTarget(ctx)
	if err != nil {
		return err
	}
	return d.remoteDocker.ExecStream(ctx, host, container, command, out)
}

func (d *Deployer) AccessoryBoot(ctx context.Context, name string) error {
	accessory, _, err := d.accessoryTarget(name)
	if err != nil {
		return err
	}
	// Push files: first. An accessory often mounts one of them, and docker
	// creates a missing bind-mount source as a *directory* — so booting before
	// the file exists silently yields a directory where a config should be,
	// and the container crash-loops on "Is a directory". Deploy already syncs
	// for the app's sake; an accessory booted on its own needs the same.
	if err := d.SyncFiles(ctx); err != nil {
		return err
	}
	containerName := accessoryContainer(d.cfg.Service, name)
	if err := d.ensureNetworks(ctx, accessory.Host, accessory.Networks); err != nil {
		return err
	}
	if accessory.IsLocalSource() {
		// Image is produced out-of-band and must already exist on the host;
		// never pull. Single-host, so this presence check is naturally fail-fast.
		ok, err := d.remoteDocker.ImageExists(ctx, accessory.Host, accessory.Image)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("accessory %q: source: local — image %q not found on host %s (build or load it out-of-band before booting)", name, accessory.Image, accessory.Host)
		}
	} else if err := d.pullImage(ctx, accessory.Host, "", accessory.Image); err != nil {
		return err
	}
	if err := d.remoteDocker.StopAndRemove(ctx, accessory.Host, containerName); err != nil {
		return err
	}
	envFile, err := secrets.Render(accessory.Env, nil, accessory.SecretCommand)
	if err != nil {
		return err
	}
	remoteEnv := ""
	if len(envFile) > 0 {
		remoteEnv = fmt.Sprintf("/tmp/%s.env", containerName)
		if err := d.ssh.Upload(ctx, accessory.Host, remoteEnv, envFile, 0o600); err != nil {
			return err
		}
	}
	// Attach accessories to the same docker network as app containers
	// (ProxyBoot.Network, default "kamal") so apps and their accessories
	// can resolve each other by container DNS. The network is created by
	// `qifa proxy boot`; without it, the accessory would land on the
	// default bridge and not be reachable from app containers.
	return d.remoteDocker.RunContainer(ctx, accessory.Host, containerName, accessory.Image, remoteEnv, accessory.Cmd, d.cfg.ProxyBoot.Network, nil, accessory.Volumes, accessory.Port, accessory.AppPort, false, accessory.GPUs, nil, nil, accessory.Networks)
}

// ensureNetworks fails when one of networks, which the config joins but qifa
// does not own, is missing on host.
func (d *Deployer) ensureNetworks(ctx context.Context, host string, networks []string) error {
	missing, err := d.remoteDocker.MissingNetworks(ctx, host, networks)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return docker.MissingNetworksError(host, missing)
	}
	return nil
}

func (d *Deployer) AccessoryLogs(ctx context.Context, name string, out io.Writer) error {
	accessory, _, err := d.accessoryTarget(name)
	if err != nil {
		return err
	}
	result, err := d.remoteDocker.Logs(ctx, accessory.Host, accessoryContainer(d.cfg.Service, name))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, result)
	return err
}

func (d *Deployer) AccessoryStop(ctx context.Context, name string) error {
	accessory, _, err := d.accessoryTarget(name)
	if err != nil {
		return err
	}
	if err := d.remoteDocker.StopContainer(ctx, accessory.Host, accessoryContainer(d.cfg.Service, name)); err != nil {
		return err
	}
	d.log.Printf("stopped accessory %s on %s", name, accessory.Host)
	return nil
}

func (d *Deployer) AccessoryStart(ctx context.Context, name string) error {
	accessory, _, err := d.accessoryTarget(name)
	if err != nil {
		return err
	}
	if err := d.remoteDocker.StartContainer(ctx, accessory.Host, accessoryContainer(d.cfg.Service, name)); err != nil {
		return err
	}
	d.log.Printf("started accessory %s on %s", name, accessory.Host)
	return nil
}

func (d *Deployer) AccessoryRestart(ctx context.Context, name string) error {
	if err := d.AccessoryStop(ctx, name); err != nil {
		return err
	}
	return d.AccessoryStart(ctx, name)
}

func (d *Deployer) AccessoryRemove(ctx context.Context, name string) error {
	accessory, _, err := d.accessoryTarget(name)
	if err != nil {
		return err
	}
	if err := d.remoteDocker.StopAndRemove(ctx, accessory.Host, accessoryContainer(d.cfg.Service, name)); err != nil {
		return err
	}
	d.log.Printf("removed accessory %s on %s", name, accessory.Host)
	return nil
}

func (d *Deployer) AccessoryExec(ctx context.Context, name, command string, out io.Writer) error {
	accessory, _, err := d.accessoryTarget(name)
	if err != nil {
		return err
	}
	return d.remoteDocker.ExecStream(ctx, accessory.Host, accessoryContainer(d.cfg.Service, name), command, out)
}

func (d *Deployer) accessoryTarget(name string) (config.Accessory, string, error) {
	accessory, ok := d.cfg.Accessories[name]
	if !ok {
		return config.Accessory{}, "", fmt.Errorf("unknown accessory %s", name)
	}
	return accessory, accessory.Host, nil
}

func accessoryContainer(service, name string) string {
	return service + "-accessory-" + name
}

func (d *Deployer) healthCheck(ctx context.Context, host, targetHost string, targetPort int, containerName, imageRef string, useProxy bool) error {
	if targetPort == 0 {
		_, err := d.remoteDocker.Exec(ctx, host, containerName, "true")
		if err != nil {
			return d.withContainerDiagnostics(ctx, host, containerName, err)
		}
		return nil
	}
	hc := d.cfg.Health()
	path := hc.Path
	if path == "" {
		if useProxy {
			path = "/up"
		} else {
			path = "/"
		}
	}
	// --connect-timeout / --max-time bound every curl attempt by the
	// configured Healthcheck.Timeout (default 5s after validation). Without
	// them, a hung container can leave curl waiting at curl's defaults (5
	// minute connect timeout, no overall cap), which makes a deploy look
	// indefinitely stuck instead of failing fast.
	timeout := max(int(hc.Timeout.Seconds()), 1)
	interval := int(hc.Interval.Seconds())
	command := healthcheckCommand(targetHost, targetPort, path, timeout, interval, healthAttempts(hc))
	// A probe of a container address (not a published port on loopback)
	// needs a route from the host to the docker network. On Linux docker's
	// bridges are host interfaces and that route exists. Where the daemon
	// runs in a VM — Docker Desktop, Colima, OrbStack on macOS or Windows —
	// the networks live inside the VM and the address is unreachable from
	// the host, so a healthy container failed its check. There the same
	// probe runs in a throwaway container on the app's network instead.
	if targetHost != "127.0.0.1" {
		inVM, err := d.hostDockerInVM(ctx, host)
		if err != nil {
			return err
		}
		if inVM {
			err = d.probeInNetwork(ctx, host, imageRef, command)
			if err != nil {
				return d.withContainerDiagnostics(ctx, host, containerName, err)
			}
			return nil
		}
	}
	_, err := d.ssh.Run(ctx, host, command)
	if err != nil {
		return d.withContainerDiagnostics(ctx, host, containerName, err)
	}
	return nil
}

// probeInNetwork runs the probe command in a throwaway container on the
// estate network. It uses the app's own image first: that is on the host
// already, so the check needs no registry, and most images have a shell and
// curl or wget. Only an image without them (distroless, scratch) falls back
// to probeImage — told apart by exit status 126/127, which is what docker
// gives for a missing sh and what the probe gives for a missing client, where
// an unhealthy app exits 1.
func (d *Deployer) probeInNetwork(ctx context.Context, host, imageRef, command string) error {
	run := func(image string) error {
		_, err := d.ssh.Run(ctx, host, "docker run --rm --network "+shellQuoteB(d.cfg.ProxyBoot.Network)+" --entrypoint sh "+shellQuoteB(image)+" -c "+shellQuoteB(command))
		return err
	}
	err := run(imageRef)
	var remote *ssh.RemoteError
	if err == nil || !errors.As(err, &remote) || (remote.ExitStatus != 126 && remote.ExitStatus != 127) {
		return err
	}
	d.log.Printf("%s has no shell, curl or wget to run the health check with; using %s", imageRef, probeImage)
	if err := d.ensureProbeImage(ctx, host); err != nil {
		return err
	}
	return run(probeImage)
}

// hostDockerInVM reports whether host's docker daemon runs in a VM rather
// than on the host itself: true for any host that is not Linux, since docker
// containers are Linux processes and elsewhere need one.
func (d *Deployer) hostDockerInVM(ctx context.Context, host string) (bool, error) {
	d.dockerInVMMu.Lock()
	defer d.dockerInVMMu.Unlock()
	if v, ok := d.dockerInVM[host]; ok {
		return v, nil
	}
	out, err := d.ssh.Run(ctx, host, "uname -s")
	if err != nil {
		return false, fmt.Errorf("check the OS of %s: %w", host, err)
	}
	inVM := strings.TrimSpace(out) != "Linux"
	if d.dockerInVM == nil {
		d.dockerInVM = map[string]bool{}
	}
	d.dockerInVM[host] = inVM
	return inVM, nil
}

// ensureProbeImage makes probeImage present on host, pulling it only when
// missing so a repeat deploy contacts no registry for it.
func (d *Deployer) ensureProbeImage(ctx context.Context, host string) error {
	exists, err := d.remoteDocker.ImageExists(ctx, host, probeImage)
	if err != nil || exists {
		return err
	}
	d.log.Printf("pulling %s on %s for the health check", probeImage, host)
	return d.remoteDocker.Pull(ctx, host, "", probeImage)
}

// healthcheckCommand builds the probe that runs where the container does.
//
// curl is not a given: a minimal image (docker:cli, alpine) has none, and the
// failure then reads "curl: not found" five times over — which says nothing
// about the app it was meant to be checking. busybox wget is present almost
// everywhere curl is not, so try both and say so plainly when neither exists.
// healthAttempts is how many probes fit in deploy_timeout: each takes up to
// timeout, with interval between them. The defaults (30s, 5s, 2s) make five.
func healthAttempts(hc config.Healthcheck) int {
	per := hc.Timeout + hc.Interval
	if per <= 0 {
		return 5
	}
	return max(1, int((hc.DeployTimeout+per-1)/per))
}

func healthcheckCommand(host string, port int, path string, timeout, interval, attempts int) string {
	url := fmt.Sprintf("http://%s:%d%s", host, port, path)
	probe := fmt.Sprintf(
		"if command -v curl >/dev/null 2>&1; then curl -fsS --connect-timeout %d --max-time %d %q; "+
			"elif command -v wget >/dev/null 2>&1; then wget -q -T %d -O /dev/null %q; "+
			"else echo 'healthcheck needs curl or wget, and this host has neither' >&2; exit 127; fi",
		timeout, timeout, url, timeout, url)
	seq := make([]string, attempts)
	for i := range seq {
		seq[i] = strconv.Itoa(i + 1)
	}
	return fmt.Sprintf("for i in %s; do %s && exit 0; sleep %d; done; exit 1", strings.Join(seq, " "), probe, interval)
}

func (d *Deployer) failDeployment(deployment state.Deployment, cause error) error {
	return fleet.Audit{Store: d.store}.Fail(deployment, cause)
}

func (d *Deployer) withContainerDiagnostics(ctx context.Context, host, containerName string, cause error) error {
	lines := []string{cause.Error()}
	if state, err := d.remoteDocker.ContainerState(ctx, host, containerName); err == nil && strings.TrimSpace(state) != "" {
		lines = append(lines, "container_state: "+strings.TrimSpace(state))
	}
	if logs, err := d.remoteDocker.Logs(ctx, host, containerName); err == nil && strings.TrimSpace(logs) != "" {
		lines = append(lines, "container_logs:")
		lines = append(lines, strings.TrimSpace(logs))
	}
	// A container that dies at startup is very often looking for an accessory
	// that is not there: accessories are booted separately from app deploys,
	// so nothing in a deploy would otherwise mention them. The app sees only
	// a name that will not resolve.
	if accessories := d.accessoryDiagnostics(ctx); len(accessories) > 0 {
		lines = append(lines, "accessories:")
		lines = append(lines, accessories...)
	}
	return fmt.Errorf("%s", strings.Join(lines, "\n"))
}

// accessoryDiagnostics reports whether each declared accessory is actually
// running, as one line per accessory.
func (d *Deployer) accessoryDiagnostics(ctx context.Context) []string {
	names := sortedAccessoryNames(d.cfg.Accessories)

	lines := make([]string, 0, len(names))
	for _, name := range names {
		accessory := d.cfg.Accessories[name]
		container := accessoryContainer(d.cfg.Service, name)
		state, err := d.remoteDocker.ContainerState(ctx, accessory.Host, container)
		lines = append(lines, "  "+formatAccessoryState(name, container, state, err))
	}
	return lines
}

func sortedAccessoryNames(accessories map[string]config.Accessory) []string {
	names := make([]string, 0, len(accessories))
	for name := range accessories {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// formatAccessoryState turns a docker inspect result into the line an operator
// needs, including the command that fixes the common case.
func formatAccessoryState(name, container, state string, err error) string {
	state = strings.TrimSpace(state)
	switch {
	case err != nil || state == "":
		return fmt.Sprintf("%s: no container %s — run `qifa accessory boot %s`", name, container, name)
	case strings.HasPrefix(state, "running"):
		return fmt.Sprintf("%s (%s): running", name, container)
	default:
		return fmt.Sprintf("%s (%s): %s — run `qifa accessory boot %s`", name, container, state, name)
	}
}

func (d *Deployer) updateStatus(deployment state.Deployment, next state.Status) error {
	return fleet.Audit{Store: d.store}.Status(deployment, next)
}

func (d *Deployer) appendEvent(deploymentID, host, role, eventType, message string) error {
	return fleet.Audit{Store: d.store}.Event(deploymentID, host, role, eventType, message)
}

func (d *Deployer) containerName(role, version string) string {
	return fmt.Sprintf("%s-%s-%s", d.cfg.Service, role, version)
}

func (d *Deployer) defaultTarget(ctx context.Context) (host string, container string, err error) {
	for _, role := range orderedRoles(d.cfg.Servers) {
		server := d.cfg.Servers[role]
		for _, h := range server.Hosts {
			name, lookupErr := d.findRunningContainer(ctx, h, role)
			if lookupErr != nil {
				return "", "", lookupErr
			}
			if name != "" {
				return h, name, nil
			}
		}
	}
	return "", "", errors.New("no running container found")
}

func (d *Deployer) cleanupPriorContainer(ctx context.Context, host, previousContainer, currentContainer string) error {
	if previousContainer == "" || previousContainer == currentContainer {
		return nil
	}
	return d.remoteDocker.StopContainer(ctx, host, previousContainer)
}

// SweepStaleContainers walks every role/host and removes any orphan running
// labeled container — defined as any running labeled container that isn't the
// most-recently-created one (the legitimate active). Stopped containers are
// left in place as rollback candidates (managed by Prune). Idempotent in the
// happy case.
func (d *Deployer) SweepStaleContainers(ctx context.Context) error {
	for _, role := range orderedRoles(d.cfg.Servers) {
		for _, host := range d.cfg.Servers[role].Hosts {
			containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
			if err != nil {
				return err
			}
			sawActive := false
			for _, c := range containers {
				if c.State != "running" && c.State != "restarting" {
					continue
				}
				if !sawActive {
					sawActive = true
					continue
				}
				d.log.Printf("sweeping orphan container %s on %s", c.Name, host)
				if err := d.remoteDocker.StopAndRemove(ctx, host, c.Name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (d *Deployer) findRunningContainer(ctx context.Context, host, role string) (string, error) {
	c, err := d.findRunningContainerInfo(ctx, host, role)
	return c.Name, err
}

// findRunningContainerInfo is the role's running container on host, with its
// labels; a zero value when none runs.
func (d *Deployer) findRunningContainerInfo(ctx context.Context, host, role string) (docker.ContainerInfo, error) {
	containers, err := d.remoteDocker.ListContainersByService(ctx, host, d.cfg.Service, role)
	if err != nil {
		return docker.ContainerInfo{}, err
	}
	for _, c := range containers {
		if c.State == "running" || c.State == "restarting" {
			return c, nil
		}
	}
	return docker.ContainerInfo{}, nil
}

func (d *Deployer) appPort(role string, server config.Server) int {
	return d.cfg.AppPort(role)
}

func orderedRoles(servers map[string]config.Server) []string {
	return fleet.OrderedRoles(servers)
}

// resolveVersion is version.Resolve; kept as a name so the Docker path reads
// as it did before the logic moved to be shared with the native backend.
func resolveVersion(explicit string, allowDirty bool) (string, error) {
	return version.Resolve(explicit, allowDirty)
}

func deploymentID(version string) string {
	return fmt.Sprintf("%d-%s", time.Now().UTC().Unix(), version)
}
