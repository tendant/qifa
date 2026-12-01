package config

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"
)

// Starter is what `qifa init` knows when it writes a config: the smallest
// one that deploys as written, shaped by the project directory and the
// flags. The zero value is the plain starter: nginx on this machine.
type Starter struct {
	Service string // default "myapp"
	Host    string // an SSH host[:port]; "" deploys to this machine ("local")
	SSHUser string // the SSH user, written as ssh.user; "" leaves it to ~/.ssh/config
	Domain  string // serve through kamal-proxy at https://Domain
	Build   bool   // build the Dockerfile in Context on each host instead of pulling nginx
	Context string // the build context, relative to where qifa runs; default "."
	AppPort int    // what the container listens on; default 80

	// Image pulls this image instead of nginx (or building a Dockerfile).
	Image string
	// Repo builds this git repository on each host instead, at Ref (the
	// repo's default branch when "").
	Repo, Ref string
	// HealthPath is the route that must answer 2xx; default "/".
	HealthPath string
	// HTTPOnly serves Domain over plain HTTP, with no certificate: for a
	// name Let's Encrypt can't reach, such as a nip.io name for a private
	// address.
	HTTPOnly bool
	// Env is written as env.clear, in this order.
	Env []EnvVar
	// Volumes are the role's docker -v mounts, host_path:container_path.
	Volumes []string
}

// EnvVar is one plain environment variable.
type EnvVar struct{ Name, Value string }

// Builds says whether the image is built on the hosts (from the Dockerfile
// here or from Repo) rather than pulled.
func (s Starter) Builds() bool { return s.Build || s.Repo != "" }

// DetectStarter fills a Starter from dir, where the config will live: the
// service is named after the directory, and a Dockerfile there means
// building it, on the port its last EXPOSE names.
func DetectStarter(dir string) Starter {
	var s Starter
	if abs, err := filepath.Abs(dir); err == nil {
		s.Service = serviceNameFrom(filepath.Base(abs))
	}
	if data, err := os.ReadFile(filepath.Join(dir, "Dockerfile")); err == nil {
		s.Build = true
		s.Context = filepath.Clean(dir)
		s.AppPort = exposedPort(data)
	}
	return s
}

var (
	nonServiceChars = regexp.MustCompile(`[^a-z0-9]+`)
	validSSHUser    = regexp.MustCompile(`^[a-z_][a-z0-9_.-]*$`)
	validService    = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	validEnvName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	plainScalar     = regexp.MustCompile(`^[A-Za-z0-9_/.~][A-Za-z0-9_./@:+=~-]*$`)
)

// ServiceName turns a name into a service name, as qifa init names a
// service after its directory; "" when nothing usable is left.
func ServiceName(name string) string { return serviceNameFrom(name) }

// yamlScalar writes v as a YAML scalar: bare when that reads back as the
// same string, else double-quoted.
func yamlScalar(v string) string {
	switch strings.ToLower(v) {
	case "", "true", "false", "yes", "no", "on", "off", "null", "y", "n", "~":
		return strconv.Quote(v)
	}
	if _, err := strconv.ParseFloat(v, 64); err == nil || !plainScalar.MatchString(v) || strings.Contains(v, ": ") {
		return strconv.Quote(v)
	}
	return v
}

// serviceNameFrom turns a directory name into a service name: lower case,
// letters and digits joined by single dashes. qifa names containers after
// the service, so it keeps to what Docker accepts everywhere.
func serviceNameFrom(name string) string {
	name = strings.Trim(nonServiceChars.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		return ""
	}
	return name
}

// exposedPort is the first port of a Dockerfile's last EXPOSE, the one the
// final stage of a multi-stage build declares; 0 when there is none, or it
// is a build argument.
func exposedPort(dockerfile []byte) int {
	port := 0
	scanner := bufio.NewScanner(bytes.NewReader(dockerfile))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 || !strings.EqualFold(fields[0], "EXPOSE") {
			continue
		}
		p, err := strconv.Atoi(strings.SplitN(fields[1], "/", 2)[0])
		if err != nil || p < 1 || p > 65535 {
			port = 0
			continue
		}
		port = p
	}
	return port
}

// SetHost takes --host as given, user@host[:port], and puts the user in
// SSHUser: qifa reads the SSH user from ssh.user, never from hosts.
func (s *Starter) SetHost(v string) {
	v = strings.TrimSpace(v)
	if i := strings.LastIndex(v, "@"); i > 0 { // "@box" stays whole, and Check rejects it
		s.SSHUser, v = v[:i], v[i+1:]
	}
	s.Host = v
}

// Check rejects flag values that would not survive being written into YAML
// unquoted; whether they make a working config is Load's job.
func (s Starter) Check() error {
	if s.SSHUser != "" && !validSSHUser.MatchString(s.SSHUser) {
		return fmt.Errorf("--host: SSH user %q is not a user name", s.SSHUser)
	}
	if s.Host == "" && s.SSHUser != "" {
		return fmt.Errorf("--host %s@: give the host after the @", s.SSHUser)
	}
	for name, v := range map[string]string{"--host": s.Host, "--domain": s.Domain} {
		if v != "" && strings.ContainsAny(v, " \t\n,[]{}#:'\"@") && !(name == "--host" && hostWithPort(v)) {
			return fmt.Errorf("%s %q: give one bare name or address", name, v)
		}
	}
	if strings.Contains(s.Domain, "/") {
		return fmt.Errorf("--domain %q: give the name only, without https:// or a path", s.Domain)
	}
	if s.Service != "" && !validService.MatchString(s.Service) {
		return fmt.Errorf("--service %q: use lower-case letters, digits and dashes, starting with a letter", s.Service)
	}
	if s.Image != "" && s.Repo != "" {
		return errors.New("--image and --repo: give one (pull an image, or build a repo)")
	}
	if s.Ref != "" && s.Repo == "" {
		return errors.New("--ref goes with --repo")
	}
	for name, v := range map[string]string{"--image": s.Image, "--repo": s.Repo, "--ref": s.Ref} {
		if strings.ContainsAny(v, " \t\n") {
			return fmt.Errorf("%s %q: no spaces", name, v)
		}
	}
	if s.AppPort < 0 || s.AppPort > 65535 {
		return fmt.Errorf("--port %d: give a port from 1 to 65535", s.AppPort)
	}
	if s.HealthPath != "" && (!strings.HasPrefix(s.HealthPath, "/") || strings.ContainsAny(s.HealthPath, " \t\n")) {
		return fmt.Errorf("--health-path %q: give a path such as /up", s.HealthPath)
	}
	if s.HTTPOnly && s.Domain == "" {
		return errors.New("--http goes with --domain (it serves the domain without a certificate)")
	}
	seen := map[string]bool{}
	for _, e := range s.Env {
		if !validEnvName.MatchString(e.Name) {
			return fmt.Errorf("--env %s: %q is not a variable name", e.Name+"="+e.Value, e.Name)
		}
		if seen[e.Name] {
			return fmt.Errorf("--env %s: given twice", e.Name)
		}
		seen[e.Name] = true
	}
	for _, v := range s.Volumes {
		host, ctr, ok := strings.Cut(v, ":")
		if !ok || host == "" || !strings.HasPrefix(ctr, "/") || strings.ContainsAny(v, " \t\n") {
			return fmt.Errorf("--volume %q: give host_path:/container/path", v)
		}
	}
	return nil
}

// hostWithPort allows the one colon an SSH host may carry: host:port.
func hostWithPort(v string) bool {
	host, port, ok := strings.Cut(v, ":")
	if !ok || host == "" || strings.ContainsAny(host, " \t\n,[]{}#:'\"") {
		return false
	}
	_, err := strconv.Atoi(port)
	return err == nil
}

// YAML renders the starter config.
func (s Starter) YAML() string {
	if s.Service == "" {
		s.Service = "myapp"
	}
	if s.AppPort == 0 {
		s.AppPort = 80
	}
	if s.Context == "" {
		s.Context = "."
	}
	if s.HealthPath == "" {
		s.HealthPath = "/"
	}
	if strings.ContainsAny(s.Context, " \t:#\"'[]{},&*!|>%@`\\") {
		s.Context = strconv.Quote(s.Context) // a YAML double-quoted string
	}
	// Addr is the machine itself, for the URL and the DNS hint: the host
	// without its SSH port.
	addr := s.Host
	if host, _, ok := strings.Cut(addr, ":"); ok {
		addr = host
	}
	data := struct {
		Starter
		Addr, Scheme, Ports string
		Builds              bool
	}{s, addr, "https", "ports 80 and 443", s.Builds()}
	if s.HTTPOnly {
		data.Scheme, data.Ports = "http", "port 80"
	}
	var buf bytes.Buffer
	if err := starterTemplate.Execute(&buf, data); err != nil {
		panic(err) // the template is fixed; tests render every shape
	}
	return buf.String()
}

// WriteStarter writes s to path, creating its directory.
func WriteStarter(path string, s Starter) error {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, []byte(s.YAML()), 0o644)
}

// WriteSample writes the plain starter.
func WriteSample(path string) error { return WriteStarter(path, Starter{}) }

// sampleConfig is the plain starter. Each commented block in it loads once
// uncommented; TestSampleConfigBlocksLoad keeps that true.
var sampleConfig = Starter{}.YAML()

var starterTemplate = template.Must(template.New("starter").Funcs(template.FuncMap{"q": yamlScalar}).Parse(
	`
{{- if .Builds -}}
# qifa.yaml: builds {{if .Repo}}{{.Repo}}{{else}}the Dockerfile{{end}} and deploys it as written, once your app
# answers 2xx at healthcheck.path ({{.HealthPath}} below{{if eq .HealthPath "/"}}; set it to your health route{{end}}).
{{- if .Domain}}
# Point DNS for {{.Domain}} at {{if .Addr}}{{.Addr}}{{else}}this machine{{end}} and open {{.Ports}} there first.
# Then run "qifa deploy" and open {{.Scheme}}://{{.Domain}}.
{{- else}}
# Then run "qifa deploy" and open http://{{if .Addr}}{{.Addr}}{{else}}localhost{{end}}:8765.
{{- end}}
# Edit from there; "qifa config" checks your changes.
{{- else if .Domain -}}
# qifa.yaml: deploys as written once DNS for {{.Domain}} points at
# {{if .Addr}}{{.Addr}}{{else}}this machine{{end}} and {{.Ports}} {{if .HTTPOnly}}is{{else}}are{{end}} open there. Run "qifa deploy",
# then open {{.Scheme}}://{{.Domain}}. Edit from there; "qifa config" checks your changes.
{{- else -}}
# qifa.yaml: deploys as written. Run "qifa deploy", then open
# http://{{if .Addr}}{{.Addr}}{{else}}localhost{{end}}:8765. Edit from there; "qifa config" checks your changes.
{{- end}}
service: {{.Service}}
{{- if .Repo}}
image: {{printf "%-20s" .Service}} # built from the repo; see builder: below
{{- else if .Build}}
image: {{printf "%-20s" .Service}} # built from the Dockerfile; see builder: below
{{- else if .Image}}
image: {{q .Image}}
{{- else}}
image: nginx:1.27-alpine    # an image with a tag, or set builder: below
{{- end}}

servers:
  web:
{{- if .Host}}
    hosts: {{printf "%-16s" (printf "[%s]" .Host)}} # over SSH; see ssh: below
{{- else}}
    hosts: [local]          # "local" is this machine (no SSH); or SSH hosts: [10.0.0.11]
{{- end}}
{{- if not .Domain}}
    port: 8765              # published on the host
{{- end}}
    app_port: {{printf "%-13d" .AppPort}} # what the container listens on
{{- if .Domain}}
    proxy: true             # served through kamal-proxy; see proxy: below
{{- else}}
    proxy: false            # true (with proxy: below) for a domain and HTTPS
{{- end}}
{{- if .Volumes}}
    volumes:                # host_path:container_path
{{- range .Volumes}}
      - {{q .}}
{{- end}}
{{- end}}

healthcheck:
  path: {{printf "%-19s" (q .HealthPath)}} # must answer 2xx before the deploy counts
{{- if .Repo}}

# Clones the repo on each host and builds its Dockerfile there; no registry
# needed. Each host needs read access to the repo (for a git@ URL, a key).
builder:
  host: per_target
  repo: {{q .Repo}}
{{- if .Ref}}
  ref: {{q .Ref}}
{{- end}}
{{- else if .Build}}
{{- if .Domain}}

# Uploads this directory to each host and builds there; no registry needed.
{{- else}}

# --- Build your own image instead of pulling one ---------------------------
# Uploads this directory to each host and builds there; no registry needed.
{{- end}}
builder:
  host: per_target
  context: {{.Context}}
{{- else}}

# --- Build your own image instead of pulling one ---------------------------
# Uploads this directory to each host and builds there; no registry needed.
#builder:
#  host: per_target
#  context: .
{{- end}}

# --- Environment ----------------------------------------------------------
{{- if .Env}}
env:
  clear:
{{- range .Env}}
    {{.Name}}: {{q .Value}}
{{- end}}
#  secret: [DATABASE_URL]          # read from your shell at deploy time
{{- else}}
#env:
#  clear:
#    APP_ENV: production
#  secret: [DATABASE_URL]          # read from your shell at deploy time
{{- end}}
{{- if and .Domain .HTTPOnly}}

# Served through kamal-proxy over plain HTTP, with no certificate. The first
# deploy starts kamal-proxy on the host (port 80) if it is not running.
proxy:
  host: {{.Domain}}
  app_port: {{.AppPort}}
{{- else if .Domain}}

# The first deploy starts kamal-proxy on the host (ports 80 and 443) if it
# is not running, and kamal-proxy gets a Let's Encrypt certificate.
proxy:
  host: {{.Domain}}
  app_port: {{.AppPort}}
  ssl: true
  tls:
    source: kamal
{{- else}}

# --- A domain with HTTPS, through kamal-proxy -----------------------------
# Set servers.web.proxy to true and drop servers.web.port. The first deploy
# starts kamal-proxy on the host (ports 80 and 443) if it is not running.
#proxy:
#  host: app.example.com
#  app_port: {{.AppPort}}
#  ssl: true
#  tls:
#    source: kamal                 # kamal-proxy gets a Let's Encrypt certificate
{{- end}}

# --- Remote hosts over SSH ------------------------------------------------
{{- if .SSHUser}}
ssh:
  user: {{.SSHUser}}
#  key: ~/.ssh/id_ed25519          # default: your SSH agent and ~/.ssh keys
{{- else}}
{{- if .Host}}
# Without ssh.user qifa connects as ~/.ssh/config says for the host, or as
# your local user name.
{{- end}}
#ssh:
#  user: deploy
#  key: ~/.ssh/id_ed25519
{{- end}}
`))
