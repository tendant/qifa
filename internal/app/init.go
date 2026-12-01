package app

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tendant/qifa/internal/config"
	"github.com/tendant/qifa/internal/fleet"
)

// InitResult is `qifa init --json`: what was (or, with --dry-run, would be)
// written, and what to do next.
type InitResult struct {
	Schema  int      `json:"schema"`
	Path    string   `json:"path"`
	Written bool     `json:"written"`
	Service string   `json:"service"`
	Config  string   `json:"config"`
	Notes   []string `json:"notes"`
}

// runInit writes a starter config that deploys as written: shaped by the
// directory it goes in (its name, its Dockerfile) and by the flags. It
// checks the result loads before writing, and never replaces an existing
// file without --force.
func runInit(args []string, stdout io.Writer) error {
	single := map[string]string{}
	for _, f := range []string{"--host", "--domain", "--service", "--image", "--repo", "--ref", "--port", "--health-path"} {
		v, rest, err := takeFlag(args, f)
		if err != nil {
			return err
		}
		single[f], args = v, rest
	}
	envs, args, err := takeFlags(args, "--env")
	if err != nil {
		return err
	}
	volumes, args, err := takeFlags(args, "--volume")
	if err != nil {
		return err
	}
	path := "qifa.yaml"
	force, dryRun, asJSON, httpOnly := false, false, false, false
	for _, a := range args {
		switch {
		case a == "--force":
			force = true
		case a == "--dry-run" || a == "-n":
			dryRun = true
		case a == "--json":
			asJSON = true
		case a == "--http":
			httpOnly = true
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("unknown flag %q", a)
		default:
			path = a
		}
	}
	if _, err := os.Stat(path); err == nil && !force {
		return fmt.Errorf("%s already exists; not overwriting it (qifa init --force replaces it)", path)
	}

	starter := config.DetectStarter(filepath.Dir(path))
	starter.SetHost(single["--host"])
	starter.Domain = strings.ToLower(strings.TrimSpace(single["--domain"]))
	if v := strings.TrimSpace(single["--service"]); v != "" {
		starter.Service = v
	}
	starter.Image = strings.TrimSpace(single["--image"])
	starter.Repo = strings.TrimSpace(single["--repo"])
	starter.Ref = strings.TrimSpace(single["--ref"])
	if starter.Image != "" || starter.Repo != "" {
		starter.Build, starter.Context = false, "" // the flag wins over a Dockerfile here
	}
	if v := strings.TrimSpace(single["--port"]); v != "" {
		port, err := strconv.Atoi(v)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("--port %q: give a port from 1 to 65535", v)
		}
		starter.AppPort = port
	}
	starter.HealthPath = strings.TrimSpace(single["--health-path"])
	starter.HTTPOnly = httpOnly
	for _, e := range envs {
		name, value, ok := strings.Cut(e, "=")
		if !ok {
			return fmt.Errorf("--env %q: give NAME=value", e)
		}
		starter.Env = append(starter.Env, config.EnvVar{Name: name, Value: value})
	}
	starter.Volumes = volumes
	if err := starter.Check(); err != nil {
		return err
	}

	// Load what would be written before writing it, so init never leaves a
	// config qifa itself rejects.
	scratch, err := os.MkdirTemp("", "qifa-init-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	if err := config.WriteStarter(filepath.Join(scratch, "qifa.yaml"), starter); err != nil {
		return err
	}
	if _, err := config.Load(filepath.Join(scratch, "qifa.yaml")); err != nil {
		return fmt.Errorf("the starter config for these flags does not load: %w", err)
	}
	if !dryRun {
		if err := config.WriteStarter(path, starter); err != nil {
			return err
		}
	}
	notes := initNotes(starter)
	if asJSON {
		service := starter.Service
		if service == "" {
			service = "myapp"
		}
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		return enc.Encode(InitResult{Schema: fleet.ReportSchema, Path: path, Written: !dryRun, Service: service, Config: starter.YAML(), Notes: notes})
	}
	if dryRun {
		fmt.Fprint(stdout, starter.YAML())
		fmt.Fprintf(stdout, "\n# --dry-run: not written to %s\n", path)
		return nil
	}
	fmt.Fprintf(stdout, "wrote starter config to %s\n", path)
	for _, n := range notes[:len(notes)-1] {
		fmt.Fprintln(stdout, "  "+n)
	}
	fmt.Fprintln(stdout, notes[len(notes)-1])
	return nil
}

// initNotes is what to know before the first deploy; the last one is the
// next step.
func initNotes(s config.Starter) []string {
	var notes []string
	switch {
	case s.Repo != "":
		notes = append(notes, "each host clones "+s.Repo+" and builds its Dockerfile, so it needs read access to the repo")
	case s.Build && s.AppPort != 0:
		notes = append(notes, fmt.Sprintf("found a Dockerfile: each host builds it; the app listens on %d (its EXPOSE)", s.AppPort))
	case s.Build:
		notes = append(notes, "found a Dockerfile: each host builds it; it has no EXPOSE, so set servers.web.app_port to the port your app listens on (80 now)")
	}
	if s.Builds() && s.HealthPath == "" {
		notes = append(notes, "healthcheck.path is /: set it to a route your app answers with 2xx (such as /up), or the deploy fails")
	}
	if s.Host != "" {
		who := "as ~/.ssh/config says, or as your local user (--host user@host to choose)"
		if s.SSHUser != "" {
			who = "as " + s.SSHUser
		}
		notes = append(notes, fmt.Sprintf("qifa connects to %s over SSH %s, and needs Docker there, which qifa doesn't install; qifa doctor checks both", s.Host, who))
	}
	switch {
	case s.Domain != "" && s.HTTPOnly:
		notes = append(notes, fmt.Sprintf("before deploying, make sure %s resolves to the host and port 80 is open", s.Domain))
	case s.Domain != "":
		notes = append(notes, fmt.Sprintf("before deploying, point DNS for %s at the host and open ports 80 and 443", s.Domain))
	}
	return append(notes, "next: qifa deploy (qifa config shows what qifa reads)")
}

// takeFlags takes every value of a flag that may repeat.
func takeFlags(args []string, flag string) ([]string, []string, error) {
	var values, rest []string
	for i := 0; i < len(args); i++ {
		if args[i] != flag {
			rest = append(rest, args[i])
			continue
		}
		if i+1 >= len(args) {
			return nil, nil, fmt.Errorf("%s requires a value", flag)
		}
		values = append(values, args[i+1])
		i++
	}
	return values, rest, nil
}
