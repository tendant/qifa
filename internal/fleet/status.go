package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tendant/qifa/internal/state"
)

// HostStatus is what `qifa status` shows for one host, in either mode: the
// role processes (containers or units), the versions available on the host,
// the one a rollback would go to, and the proxy route.
type HostStatus struct {
	Host string `json:"host"`
	Err  error  `json:"-"`

	Roles []RoleStatus `json:"roles"`
	// Health is the HTTP check's answer ("up"/"down"), or "" when none ran.
	Health string `json:"health,omitempty"`
	// Versions are newest first. Healthy marks one known to have passed a
	// health check, when the mode records that (native does).
	Versions []Version `json:"versions"`
	Rollback string    `json:"rollback,omitempty"`
	Route    string    `json:"route,omitempty"`
	Notes    []string  `json:"notes,omitempty"`
	// Installed marks a native app that runs a program installed on the
	// server rather than a release qifa uploaded: it has no versions to
	// roll back to, by design.
	Installed bool `json:"installed,omitempty"`
}

// MarshalJSON writes Err as the string "error", since an error value has no
// JSON form of its own.
func (h HostStatus) MarshalJSON() ([]byte, error) {
	type plain HostStatus
	out := struct {
		plain
		Error string `json:"error,omitempty"`
	}{plain: plain(h)}
	if h.Err != nil {
		out.Error = h.Err.Error()
	}
	if out.Roles == nil {
		out.Roles = []RoleStatus{}
	}
	if out.Versions == nil {
		out.Versions = []Version{}
	}
	return marshalPlain(out)
}

// marshalPlain is json.Marshal without HTML escaping, so a route's "->"
// reads as itself and not as "-\u003e".
func marshalPlain(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

type RoleStatus struct {
	Role    string `json:"role"`
	Version string `json:"version"` // "" when nothing runs
	State   string `json:"state"`
	Name    string `json:"name"` // container or unit
}

type Version struct {
	Version string `json:"version"`
	Healthy bool   `json:"healthy"`
}

// ReportSchema is the version of the `qifa status --json` layout. It goes up
// only when a field changes meaning or goes away; added fields keep it.
const ReportSchema = 1

// Report is `qifa status --json`: what tools other than a person read, such
// as qifa-ui. It holds the same facts as the text form.
type Report struct {
	Schema  int    `json:"schema"`
	Service string `json:"service"`
	// Mode is "docker" or "native".
	Mode string `json:"mode"`
	// Deployments are the latest from the audit log, newest first; Older
	// counts the ones left out.
	Deployments []state.Deployment `json:"deployments"`
	Older       int                `json:"older"`
	// Events are those of the newest deployment, oldest first.
	Events []state.Event `json:"events"`
	Hosts  []HostStatus  `json:"hosts"`
}

// NewReport fills a Report's history from the audit log, keeping the newest
// limit deployments; the caller adds the hosts.
func NewReport(service, mode string, deployments []state.Deployment, events []state.Event, limit int) Report {
	sorted := append([]state.Deployment(nil), deployments...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].StartedAt.After(sorted[j].StartedAt) })
	r := Report{Schema: ReportSchema, Service: service, Mode: mode, Deployments: []state.Deployment{}, Events: []state.Event{}, Hosts: []HostStatus{}}
	if len(sorted) > limit {
		r.Older = len(sorted) - limit
		sorted = sorted[:limit]
	}
	r.Deployments = append(r.Deployments, sorted...)
	if len(sorted) > 0 {
		for _, e := range events {
			if e.DeploymentID == sorted[0].ID {
				r.Events = append(r.Events, e)
			}
		}
	}
	return r
}

// CollectHosts asks every host for its status at once, keeping the hosts'
// order: a dashboard refreshing many hosts should not wait on each in turn.
func CollectHosts(ctx context.Context, hosts []string, status func(context.Context, string) HostStatus) []HostStatus {
	out := make([]HostStatus, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Go(func() { out[i] = status(ctx, host) })
	}
	wg.Wait()
	return out
}

// WriteJSON prints the report as indented JSON.
func (r Report) WriteJSON(out io.Writer) error { return writeJSON(out, r) }

// Check is one line of `qifa doctor`. Status is "ok", "FAIL", "warn" or
// "info"; only FAIL means a deploy would break.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// DoctorHost is one host's checks, with why qifa touches the host (an app
// role, the proxy, the builder, an accessory).
type DoctorHost struct {
	Host   string   `json:"host"`
	Roles  []string `json:"roles"`
	Checks []Check  `json:"checks"`
	Failed int      `json:"failed"`
}

// DoctorReport is `qifa doctor --json`. Checks are those that hold for the
// whole service rather than one host, such as registry credentials where
// qifa runs. Failed counts the hosts' FAIL checks: what makes the command
// exit non-zero.
type DoctorReport struct {
	Schema  int          `json:"schema"`
	Service string       `json:"service"`
	Mode    string       `json:"mode"`
	Checks  []Check      `json:"checks"`
	Hosts   []DoctorHost `json:"hosts"`
	Failed  int          `json:"failed"`
}

// NewDoctorReport starts an empty report; AddHost fills it.
func NewDoctorReport(service, mode string) DoctorReport {
	return DoctorReport{Schema: ReportSchema, Service: service, Mode: mode, Checks: []Check{}, Hosts: []DoctorHost{}}
}

// AddHost appends a host's checks, counting its failures.
func (r *DoctorReport) AddHost(host string, roles []string, checks []Check) {
	h := DoctorHost{Host: host, Roles: roles, Checks: checks}
	if h.Roles == nil {
		h.Roles = []string{}
	}
	if h.Checks == nil {
		h.Checks = []Check{}
	}
	for _, c := range checks {
		if c.Status == "FAIL" {
			h.Failed++
		}
	}
	r.Failed += h.Failed
	r.Hosts = append(r.Hosts, h)
}

// WriteJSON prints the report as indented JSON.
func (r DoctorReport) WriteJSON(out io.Writer) error { return writeJSON(out, r) }

func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// WriteHistory prints the latest deployments from the audit log, newest
// first, and the events of the most recent one.
func WriteHistory(out io.Writer, deployments []state.Deployment, events []state.Event, limit int) {
	sort.Slice(deployments, func(i, j int) bool { return deployments[i].StartedAt.After(deployments[j].StartedAt) })
	for i, dep := range deployments {
		if i == limit {
			fmt.Fprintf(out, "... %d older\n", len(deployments)-limit)
			break
		}
		fmt.Fprintf(out, "%s %s %s %s\n", dep.StartedAt.Format(time.RFC3339), dep.Service, dep.Version, dep.Status)
	}
	if len(deployments) == 0 {
		return
	}
	latest := deployments[0].ID
	var mine []state.Event
	for _, e := range events {
		if e.DeploymentID == latest {
			mine = append(mine, e)
		}
	}
	if len(mine) == 0 {
		return
	}
	fmt.Fprintf(out, "\nevents of %s:\n", latest)
	for _, e := range mine {
		where := e.Host
		if e.Role != "" {
			where = e.Role + " " + e.Host
		}
		msg := strings.TrimSpace(strings.SplitN(e.Message, "\n", 2)[0])
		fmt.Fprintf(out, "  %s %s %s %s\n", e.CreatedAt.Format(time.RFC3339), where, e.EventType, msg)
	}
}

// WriteHostStatus prints one host's block of `qifa status`.
func WriteHostStatus(out io.Writer, h HostStatus) {
	fmt.Fprintf(out, "\n%s\n", h.Host)
	if h.Err != nil {
		fmt.Fprintf(out, "  ERROR    %v\n", h.Err)
		return
	}
	for _, r := range h.Roles {
		if r.Version == "" {
			fmt.Fprintf(out, "  %-8s (nothing running)\n", r.Role)
			continue
		}
		fmt.Fprintf(out, "  %-8s %s  %s  %s\n", r.Role, r.Version, r.State, r.Name)
	}
	if h.Health != "" {
		fmt.Fprintf(out, "  health   %s\n", h.Health)
	}
	if len(h.Versions) > 0 {
		marked := false
		names := make([]string, len(h.Versions))
		for i, v := range h.Versions {
			names[i] = v.Version
			if v.Healthy {
				names[i] += "*"
				marked = true
			}
		}
		legend := "(newest first)"
		if marked {
			legend = "(* passed a health check; newest first)"
		}
		fmt.Fprintf(out, "  versions %s  %s\n", strings.Join(names, " "), legend)
	}
	if h.Rollback != "" {
		fmt.Fprintf(out, "  rollback %s\n", h.Rollback)
	}
	if h.Route != "" {
		fmt.Fprintf(out, "  route    %s\n", h.Route)
	}
	for _, n := range h.Notes {
		fmt.Fprintf(out, "  note     %s\n", n)
	}
}
