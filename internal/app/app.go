package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tendant/qifa/internal/config"
	"github.com/tendant/qifa/internal/deploy"
	"github.com/tendant/qifa/internal/fleet"
	"github.com/tendant/qifa/internal/native"
	"github.com/tendant/qifa/internal/state"
)

var buildVersion, buildCommit, buildDate string

// SetVersion is called from main with linker-injected build metadata.
func SetVersion(version, commit, date string) {
	buildVersion = version
	buildCommit = commit
	buildDate = date
}

func versionString() string {
	v := buildVersion
	c := buildCommit
	d := buildDate
	if v == "" || c == "" {
		if info, ok := debug.ReadBuildInfo(); ok {
			if v == "" {
				v = info.Main.Version
			}
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					if c == "" {
						c = s.Value
					}
				case "vcs.time":
					if d == "" {
						d = s.Value
					}
				}
			}
		}
	}
	if v == "" {
		v = "(devel)"
	}
	if c == "" {
		c = "unknown"
	}
	if d == "" {
		d = "unknown"
	}
	if len(c) > 12 {
		c = c[:12]
	}
	return fmt.Sprintf("qifa %s (commit %s, built %s)", v, c, d)
}

// warnOut receives config deprecation warnings; Run points it at its stderr.
var (
	warnOut  io.Writer = os.Stderr
	warnMu   sync.Mutex
	warnSeen = map[string]bool{}
)

// warnConfig prints each deprecation in cfg once per process, however many
// times a command loads the config.
func warnConfig(cfg *config.Config) {
	warnMu.Lock()
	defer warnMu.Unlock()
	for _, w := range cfg.Warnings {
		if !warnSeen[w] {
			warnSeen[w] = true
			fmt.Fprintln(warnOut, "warning: "+w)
		}
	}
}

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	warnOut = stderr
	configFile := "qifa.yaml"
	filtered := args[:0:0]
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-c", "--config":
			if i+1 >= len(args) {
				return errors.New("-c/--config requires a file argument")
			}
			configFile = args[i+1]
			i++
		default:
			filtered = append(filtered, args[i])
		}
	}
	args = filtered
	// Resolve the config path once, against the shell's directory. Loading
	// a config moves the process into the config's directory, and several
	// commands load it more than once (to learn the mode, then for real); a
	// relative -c path resolved a second time would point inside the config
	// directory and fail, e.g. `qifa -c deploy/qifa.yaml proxy boot`.
	if abs, err := filepath.Abs(configFile); err == nil {
		configFile = abs
	}

	if len(args) == 0 {
		printUsage(stdout)
		return nil
	}
	switch {
	case args[0] == "help" || args[0] == "-h" || args[0] == "--help":
		if len(args) > 1 {
			return printCommandUsage(stdout, args[1])
		}
		printUsage(stdout)
		return nil
	case wantsHelp(args[1:]):
		return printCommandUsage(stdout, args[0])
	}

	switch args[0] {
	case "version", "--version", "-v":
		_, err := fmt.Fprintln(stdout, versionString())
		return err
	case "config":
		cfg, err := config.Load(configFile)
		if err != nil {
			return err
		}
		warnConfig(cfg)
		data, err := cfg.Marshal()
		if err != nil {
			return err
		}
		_, err = stdout.Write(data)
		return err
	case "init":
		return runInit(args[1:], stdout)
	case "deploy":
		dryRun := false
		allowDirty := false
		asJSON := false
		version := ""
		rest := args[1:]
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case "--dry-run", "-n":
				dryRun = true
			case "--allow-dirty":
				allowDirty = true
			case "--json":
				asJSON = true
			case "--version":
				if i+1 >= len(rest) {
					return errors.New("--version requires a value")
				}
				version = rest[i+1]
				i++
			default:
				return fmt.Errorf("unknown flag %q", rest[i])
			}
		}
		if asJSON {
			if dryRun {
				return errors.New("--json does not work with --dry-run yet")
			}
			return runJSON(ctx, stdout, configFile, "deploy", func(b backend) error {
				b.PinVersion(version, allowDirty)
				return b.Deploy(ctx)
			})
		}
		return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
			b.PinVersion(version, allowDirty)
			if dryRun {
				return b.Plan(ctx, stdout)
			}
			return b.Deploy(ctx)
		})
	case "rollback":
		version := ""
		asJSON := false
		for _, a := range args[1:] {
			switch {
			case a == "--json":
				asJSON = true
			case strings.HasPrefix(a, "-"):
				return fmt.Errorf("unknown flag %q", a)
			case version != "":
				return errors.New("usage: qifa rollback [version] [--json]")
			default:
				version = a
			}
		}
		if asJSON {
			return runJSON(ctx, stdout, configFile, "rollback", func(b backend) error {
				return b.Rollback(ctx, version)
			})
		}
		return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
			return b.Rollback(ctx, version)
		})
	case "stop":
		return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
			return b.Stop(ctx)
		})
	case "start":
		return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
			return b.Start(ctx)
		})
	case "restart":
		return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
			return b.Restart(ctx)
		})
	case "setup":
		return runSetup(ctx, args[1:], stdout, stderr, configFile)
	case "remove":
		return runRemove(ctx, args[1:], stdout, stderr, configFile)
	case "prune":
		return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
			return b.Prune(ctx)
		})
	case "backup":
		return withRuntime(ctx, stdout, stderr, configFile, args[0], func(rt *runtime) error {
			return rt.deployer.Backup(ctx)
		})
	case "restore":
		var localPath string
		if len(args) > 1 {
			localPath = args[1]
		} else {
			localPath = os.Getenv("RESTORE_FROM")
		}
		if localPath == "" {
			return errors.New("usage: qifa restore <local-file>  (or set RESTORE_FROM=<path>)")
		}
		// Resolved against the shell's directory, not the config's: withRuntime
		// is about to move us to the config directory.
		localPath, err := filepath.Abs(localPath)
		if err != nil {
			return err
		}
		return withRuntime(ctx, stdout, stderr, configFile, args[0], func(rt *runtime) error {
			return rt.deployer.Restore(ctx, localPath)
		})
	case "sweep":
		return withRuntime(ctx, stdout, stderr, configFile, args[0], func(rt *runtime) error {
			return rt.deployer.SweepStaleContainers(ctx)
		})
	case "env":
		if len(args) < 2 || args[1] != "diff" {
			return errors.New("usage: qifa env diff")
		}
		return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
			return b.EnvDiff(ctx, stdout)
		})
	case "sync":
		return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
			return b.SyncFiles(ctx)
		})
	case "proxy":
		if len(args) < 2 {
			return errors.New("usage: qifa proxy <boot|start|stop|restart|upgrade|remove|logs|details>")
		}
		verb := args[1]
		rest := args[2:]
		if native, err := isNative(configFile); err != nil {
			return err
		} else if native {
			return runNativeProxy(ctx, verb, rest, stdout, stderr, configFile)
		}
		sshUser, rest, err := takeFlag(rest, "--ssh-user")
		if err != nil {
			return err
		}
		return withRuntime(ctx, stdout, stderr, configFile, args[0], func(rt *runtime) error {
			if sshUser != "" {
				rt.deployer.UseSSHUser(sshUser)
			}
			switch verb {
			case "boot":
				return rt.deployer.ProxyBoot(ctx)
			case "start":
				return rt.deployer.ProxyStart(ctx)
			case "stop":
				return rt.deployer.ProxyStop(ctx)
			case "restart":
				return rt.deployer.ProxyRestart(ctx)
			case "upgrade":
				return rt.deployer.ProxyUpgrade(ctx)
			case "remove":
				purge := false
				for _, a := range rest {
					if a == "--purge" {
						purge = true
					}
				}
				return rt.deployer.ProxyRemove(ctx, purge)
			case "details":
				return rt.deployer.ProxyDetails(ctx)
			case "logs":
				lines := 200
				follow := false
				for i := 0; i < len(rest); i++ {
					switch rest[i] {
					case "--follow", "-f":
						follow = true
					case "--lines", "-n":
						if i+1 >= len(rest) {
							return errors.New("--lines requires a value")
						}
						n, err := strconv.Atoi(rest[i+1])
						if err != nil {
							return fmt.Errorf("--lines: %w", err)
						}
						lines = n
						i++
					}
				}
				return rt.deployer.ProxyLogs(ctx, lines, follow)
			default:
				return errors.New("usage: qifa proxy <boot|start|stop|restart|upgrade|remove|logs|details>")
			}
		})
	case "lock":
		if len(args) < 2 {
			return errors.New("usage: qifa lock <status|release>")
		}
		switch args[1] {
		case "status":
			return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
				return b.LockStatus(ctx, stdout)
			})
		case "release":
			return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
				return b.LockRelease(ctx)
			})
		default:
			return errors.New("usage: qifa lock <status|release>")
		}
	case "reconcile":
		dryRun := false
		for _, a := range args[1:] {
			if a == "--dry-run" || a == "-n" {
				dryRun = true
			}
		}
		return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
			return b.Reconcile(ctx, stdout, dryRun)
		})
	case "doctor":
		asJSON, err := jsonFlag(args[1:])
		if err != nil {
			return err
		}
		if !asJSON {
			return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
				return b.Doctor(ctx, stdout)
			})
		}
		// Progress the deployer logs goes to stderr: stdout is the JSON alone.
		return withBackend(ctx, stderr, stderr, configFile, func(b backend) error {
			r, err := b.DoctorReport(ctx)
			if err != nil {
				return err
			}
			if err := r.WriteJSON(stdout); err != nil {
				return err
			}
			return doctorErr(b, r)
		})
	case "status":
		asJSON, err := jsonFlag(args[1:])
		if err != nil {
			return err
		}
		if !asJSON {
			return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
				return b.Status(ctx, stdout)
			})
		}
		// Progress the deployer logs goes to stderr: stdout is the JSON alone.
		return withBackend(ctx, stderr, stderr, configFile, func(b backend) error {
			r, err := b.StatusReport(ctx)
			if err != nil {
				return err
			}
			return r.WriteJSON(stdout)
		})
	case "logs":
		lines := 200
		follow := false
		rest := args[1:]
		for i := 0; i < len(rest); i++ {
			switch rest[i] {
			case "--follow", "-f":
				follow = true
			case "--lines", "-n":
				if i+1 >= len(rest) {
					return errors.New("--lines requires a value")
				}
				n, err := strconv.Atoi(rest[i+1])
				if err != nil {
					return fmt.Errorf("--lines: %w", err)
				}
				lines = n
				i++
			default:
				return fmt.Errorf("unknown flag %q", rest[i])
			}
		}
		return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
			return b.Logs(ctx, lines, follow, stdout)
		})
	case "app":
		if len(args) < 2 {
			return errors.New("usage: qifa app <exec <command> | containers>")
		}
		switch args[1] {
		case "exec":
			if len(args) < 3 {
				return errors.New("usage: qifa app exec <command>")
			}
			command := strings.Join(args[2:], " ")
			return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
				return b.Exec(ctx, command, stdout)
			})
		case "containers":
			return withRuntime(ctx, stdout, stderr, configFile, args[0], func(rt *runtime) error {
				return rt.deployer.ListContainers(ctx, stdout)
			})
		case "maintenance":
			message := "Down for maintenance"
			drainTimeout := 30 * time.Second
			rest := args[2:]
			for i := 0; i < len(rest); i++ {
				switch rest[i] {
				case "--message":
					if i+1 >= len(rest) {
						return errors.New("--message requires a value")
					}
					message = rest[i+1]
					i++
				case "--drain-timeout":
					if i+1 >= len(rest) {
						return errors.New("--drain-timeout requires a value")
					}
					d, err := time.ParseDuration(rest[i+1])
					if err != nil {
						return fmt.Errorf("--drain-timeout: %w", err)
					}
					drainTimeout = d
					i++
				default:
					return fmt.Errorf("unknown flag %q", rest[i])
				}
			}
			return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
				return b.Maintenance(ctx, message, drainTimeout)
			})
		case "live":
			return withBackend(ctx, stdout, stderr, configFile, func(b backend) error {
				return b.Live(ctx)
			})
		default:
			return errors.New("usage: qifa app <exec <command> | containers | maintenance | live>")
		}
	case "accessory":
		if len(args) < 3 {
			return errors.New("usage: qifa accessory <boot|stop|start|restart|remove|logs|exec> <name> [args...]")
		}
		verb := args[1]
		name := args[2]
		return withRuntime(ctx, stdout, stderr, configFile, args[0], func(rt *runtime) error {
			switch verb {
			case "boot":
				return rt.deployer.AccessoryBoot(ctx, name)
			case "stop":
				return rt.deployer.AccessoryStop(ctx, name)
			case "start":
				return rt.deployer.AccessoryStart(ctx, name)
			case "restart":
				return rt.deployer.AccessoryRestart(ctx, name)
			case "remove":
				return rt.deployer.AccessoryRemove(ctx, name)
			case "logs":
				return rt.deployer.AccessoryLogs(ctx, name, stdout)
			case "exec":
				if len(args) < 4 {
					return errors.New("usage: qifa accessory exec <name> <command>")
				}
				return rt.deployer.AccessoryExec(ctx, name, strings.Join(args[3:], " "), stdout)
			default:
				return errors.New("usage: qifa accessory <boot|stop|start|restart|remove|logs|exec> <name> [args...]")
			}
		})
	case "cert":
		return runCert(ctx, args[1:], stdout, stderr, configFile)
	case "native":
		return runNative(ctx, args[1:], stdout, stderr, configFile)
	default:
		printUsage(stdout)
		return fmt.Errorf("unknown command %q", args[0])
	}
}

type runtime struct {
	deployer *deploy.Deployer
}

// useConfigDir makes configFile absolute and moves the process into the
// directory holding it. Every relative path qifa touches afterwards —
// files[].src, builder.context, hooks, env.secret_command, the git checkout
// the version is read from, .qifa/state.jsonl, backups/ — then resolves
// against the config instead of against wherever the operator happened to be
// standing. That is what makes `qifa -c /srv/deploy/qifa.yaml deploy` mean the
// same thing from a laptop, a jump host, or CI.
//
// Paths the operator passes on the command line are resolved by the caller
// before this runs, since those are relative to the shell, not the config.
func useConfigDir(configFile string) (string, error) {
	abs, err := filepath.Abs(configFile)
	if err != nil {
		return "", err
	}
	if err := os.Chdir(filepath.Dir(abs)); err != nil {
		return "", fmt.Errorf("chdir to config directory: %w", err)
	}
	return abs, nil
}

// backend is the set of commands both deploy modes provide. Everything else
// is Docker-only and goes through withRuntime.
type backend interface {
	PinVersion(version string, allowDirty bool)
	Plan(ctx context.Context, out io.Writer) error
	Deploy(ctx context.Context) error
	Rollback(ctx context.Context, version string) error
	Stop(ctx context.Context) error
	Start(ctx context.Context) error
	Restart(ctx context.Context) error
	Remove(ctx context.Context, purge bool) error
	Setup(ctx context.Context, deployUser string) error
	Prune(ctx context.Context) error
	SyncFiles(ctx context.Context) error
	UseSSHUser(user string)
	Status(ctx context.Context, out io.Writer) error
	StatusReport(ctx context.Context) (fleet.Report, error)
	Logs(ctx context.Context, lines int, follow bool, out io.Writer) error
	EnvDiff(ctx context.Context, out io.Writer) error
	Reconcile(ctx context.Context, out io.Writer, dryRun bool) error
	Doctor(ctx context.Context, out io.Writer) error
	DoctorReport(ctx context.Context) (fleet.DoctorReport, error)
	LockStatus(ctx context.Context, out io.Writer) error
	LockRelease(ctx context.Context) error
	Exec(ctx context.Context, command string, out io.Writer) error
	Maintenance(ctx context.Context, message string, drainTimeout time.Duration) error
	Live(ctx context.Context) error
}

var (
	_ backend = (*deploy.Deployer)(nil)
	_ backend = (*native.Deployer)(nil)
)

func loadConfig(configFile string) (*config.Config, *state.Store, error) {
	configFile, err := useConfigDir(configFile)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := config.Load(configFile)
	if err != nil {
		return nil, nil, err
	}
	warnConfig(cfg)
	store, err := state.NewStore(".qifa/state.jsonl")
	if err != nil {
		return nil, nil, err
	}
	return cfg, store, nil
}

// jsonFlag reads the flags of a command whose only flag is --json.
func jsonFlag(args []string) (bool, error) {
	asJSON := false
	for _, a := range args {
		if a != "--json" {
			return false, fmt.Errorf("unknown flag %q", a)
		}
		asJSON = true
	}
	return asJSON, nil
}

// doctorErr is the exit error of `qifa doctor` for r, in b's mode.
func doctorErr(b backend, r fleet.DoctorReport) error {
	if _, ok := b.(*native.Deployer); ok {
		return native.DoctorErr(r)
	}
	return deploy.DoctorErr(r)
}

// withBackend runs a command both modes support, against whichever mode the
// config selects.
func withBackend(ctx context.Context, stdout, stderr io.Writer, configFile string, fn func(backend) error) error {
	return withBackendStore(ctx, stdout, stderr, configFile, nil, fn)
}

// withBackendStore is withBackend that first hands the audit store, the
// mode and the service to prep, when set.
func withBackendStore(ctx context.Context, stdout, stderr io.Writer, configFile string, prep func(store *state.Store, mode, service string), fn func(backend) error) error {
	cfg, store, err := loadConfig(configFile)
	if err != nil {
		return err
	}
	if prep != nil {
		mode := "docker"
		if cfg.IsNative() {
			mode = "native"
		}
		prep(store, mode, cfg.Service)
	}
	if cfg.IsNative() {
		n, err := native.New(cfg, store, stdout, stderr)
		if err != nil {
			return err
		}
		return fn(n)
	}
	d, err := deploy.New(cfg, store, stdout, stderr)
	if err != nil {
		return err
	}
	return fn(d)
}

// withRuntime runs a Docker-only command.
func withRuntime(ctx context.Context, stdout, stderr io.Writer, configFile, command string, fn func(*runtime) error) error {
	cfg, store, err := loadConfig(configFile)
	if err != nil {
		return err
	}
	if cfg.IsNative() {
		return fmt.Errorf("qifa %s works with containers and is not available when the config has native:", command)
	}
	d, err := deploy.New(cfg, store, stdout, stderr)
	if err != nil {
		return err
	}
	return fn(&runtime{deployer: d})
}

// commands is the usage table: the invocation, then what it does. Help for
// one command is every row whose invocation starts with its name.
var commands = [][2]string{
	{"init [path] [--host <ssh host>] [--domain <name> [--http]] [--image <ref> | --repo <url> [--ref <ref>]] [--service <name>] [--port <n>] [--health-path <path>] [--env NAME=value]... [--volume host:container]... [--force] [--dry-run] [--json]", "write a qifa.yaml that deploys as written; builds ./Dockerfile if there is one"},
	{"version", "print the build version and commit"},
	{"config", "validate the config and print it with defaults applied"},
	{"deploy [--dry-run] [--version <v>] [--allow-dirty] [--json]", "build, ship, health-check, switch traffic, prune"},
	{"rollback [version] [--json]", "run the previous version again, or the one named"},
	{"stop", "stop the running container of each role on each host"},
	{"start", "start the most recent container again"},
	{"restart", "stop, then start"},
	{"setup [--ssh-user <user>] [--deploy-user <user>] [--print [--host <host>]]", "prepare each host once (docker group, or native accounts and units)"},
	{"remove [--purge [--yes]] [--ssh-user <user>]", "tear the app down; --purge also deletes env files and data"},
	{"prune", "keep the last prune.retain stopped versions, remove the rest"},
	{"backup", "run config.backup and download the artifact"},
	{"restore <local-file>", "upload a backup and run config.restore"},
	{"sweep", "remove orphan running containers"},
	{"sync", "push config.files to the hosts"},
	{"env diff", "compare the config's env with what the running containers got"},
	{"lock <status|release>", "show or force-clear the deploy lock"},
	{"proxy <boot|start|stop|restart|upgrade|remove [--purge]|logs [--follow] [--lines N]|details>", "manage the shared kamal-proxy"},
	{"reconcile [--dry-run]", "deploy only if the hosts differ from the config"},
	{"doctor [--json]", "check every host: ssh, docker, registry, DNS, disk, clock, proxy"},
	{"status [--json]", "deployment history and active containers"},
	{"logs [--follow] [--lines N]", "logs of the active container"},
	{"app exec <command>", "run a command in the active container"},
	{"app containers", "list the app's containers per role and host"},
	{"app maintenance [--message <msg>] [--drain-timeout <duration>]", "serve a maintenance page through the proxy"},
	{"app live", "leave maintenance mode"},
	{"accessory <boot|stop|start|restart|remove|logs|exec> <name> [args...]", "manage an accessory container"},
	{"cert <issue|renew|list|remove> [args...]", "manage TLS certificates qifa issues"},
	{"help [command]", "show this list, or one command's usage"},
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: qifa [-c config.yaml] <command>")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "commands:")
	for _, c := range commands {
		fmt.Fprintf(w, "  %s\n      %s\n", c[0], c[1])
	}
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Start with: qifa init, then qifa deploy. More: README.md.")
}

// printCommandUsage prints the usage of one command, or reports that there
// is no such command.
func printCommandUsage(w io.Writer, name string) error {
	found := false
	for _, c := range commands {
		if c[0] == name || strings.HasPrefix(c[0], name+" ") {
			if !found {
				fmt.Fprintln(w, "usage:")
			}
			found = true
			fmt.Fprintf(w, "  qifa %s\n      %s\n", c[0], c[1])
		}
	}
	if !found {
		printUsage(w)
		return fmt.Errorf("unknown command %q", name)
	}
	return nil
}

// wantsHelp reports whether args ask for a command's usage: -h or --help
// anywhere before an exec's command, whose own flags are not qifa's.
func wantsHelp(args []string) bool {
	for _, a := range args {
		switch a {
		case "exec":
			return false
		case "-h", "--help":
			return true
		}
	}
	return false
}
