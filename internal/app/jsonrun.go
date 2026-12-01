package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"github.com/tendant/qifa/internal/fleet"
	"github.com/tendant/qifa/internal/state"
)

// RunEvent is one line of `qifa deploy --json` or `qifa rollback --json`,
// documented in docs/json.md. Type is "start", then any number of
// "deployment" (a status change, as the audit log records it), "event" (one
// host's step) and "log" (a line of progress), then one "result".
type RunEvent struct {
	Type   string    `json:"type"`
	Time   time.Time `json:"time"`
	Schema int       `json:"schema,omitempty"`

	// start
	Command string `json:"command,omitempty"`
	Service string `json:"service,omitempty"`
	Mode    string `json:"mode,omitempty"`

	Deployment *state.Deployment `json:"deployment,omitempty"`
	Event      *state.Event      `json:"event,omitempty"`

	// log: Stream is "stdout" or "stderr"
	Stream string `json:"stream,omitempty"`
	Line   string `json:"line,omitempty"`

	// result: Deployment is the last one recorded, if any
	OK    *bool  `json:"ok,omitempty"`
	Error string `json:"error,omitempty"`
}

type eventWriter struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func (w *eventWriter) emit(e RunEvent) {
	e.Time = time.Now().UTC()
	w.mu.Lock()
	defer w.mu.Unlock()
	w.enc.Encode(e)
}

// runJSON runs a deploy-like command with its progress as JSON lines on out.
//
// Everything else the command prints becomes "log" events: what the deployer
// writes, and also what bypasses it, such as a local `docker build`, a hook
// or a secret_command, which write to the process's own stdout and stderr.
// So for the run's length, os.Stdout and os.Stderr are pipes read back into
// events, and out is the only thing that reaches the real stdout.
func runJSON(ctx context.Context, out io.Writer, configFile, command string, fn func(backend) error) (err error) {
	w := &eventWriter{enc: json.NewEncoder(out)}
	w.enc.SetEscapeHTML(false)

	stdoutLog, stopOut, perr := captureFile(&os.Stdout, w, "stdout")
	if perr != nil {
		return perr
	}
	stderrLog, stopErr, perr := captureFile(&os.Stderr, w, "stderr")
	if perr != nil {
		stopOut()
		return perr
	}
	// Config warnings are logged as they load, so they need the pipe too.
	prevWarn := warnOut
	warnOut = stderrLog

	var last *state.Deployment
	started := false
	runErr := withBackendStore(ctx, stdoutLog, stderrLog, configFile, func(store *state.Store, mode, service string) {
		w.emit(RunEvent{Type: "start", Schema: fleet.ReportSchema, Command: command, Service: service, Mode: mode})
		started = true
		store.Observe(func(d *state.Deployment, e *state.Event) {
			if d != nil {
				copied := *d
				last = &copied
				w.emit(RunEvent{Type: "deployment", Deployment: &copied})
			} else if e != nil {
				copied := *e
				w.emit(RunEvent{Type: "event", Event: &copied})
			}
		})
	}, fn)

	// Flush every captured line before the result, so it comes last.
	stopOut()
	stopErr()
	warnOut = prevWarn

	if !started {
		// The config didn't load: there is no service to start a run for.
		w.emit(RunEvent{Type: "start", Schema: fleet.ReportSchema, Command: command})
	}
	ok := runErr == nil
	res := RunEvent{Type: "result", OK: &ok, Deployment: last}
	if runErr != nil {
		res.Error = runErr.Error()
	}
	w.emit(res)
	return runErr
}

// captureFile points *f at a pipe whose lines become log events, returning a
// writer to the pipe and a stop func that restores *f and waits for the last
// line.
func captureFile(f **os.File, w *eventWriter, stream string) (io.Writer, func(), error) {
	r, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	orig := *f
	*f = pw
	done := make(chan struct{})
	go func() {
		defer close(done)
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			if line = trimLine(line); line != "" {
				w.emit(RunEvent{Type: "log", Stream: stream, Line: line})
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					w.emit(RunEvent{Type: "log", Stream: "stderr", Line: "qifa: reading " + stream + ": " + err.Error()})
				}
				return
			}
		}
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			*f = orig
			pw.Close()
			<-done
			r.Close()
		})
	}
	return pw, stop, nil
}

// trimLine drops the newline and, for progress drawn in place with \r, all
// but the last state of the line.
func trimLine(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '\r' {
			return s[i+1:]
		}
	}
	return s
}
