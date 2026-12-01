package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestTrimLine(t *testing.T) {
	for in, want := range map[string]string{
		"plain\n":          "plain",
		"crlf\r\n":         "crlf",
		"10%\r50%\r100%\n": "100%",
		"no newline":       "no newline",
		"\n":               "",
		" kept  spaces \n": " kept  spaces ",
	} {
		if got := trimLine(in); got != want {
			t.Errorf("trimLine(%q) = %q, want %q", in, got, want)
		}
	}
}

// What a command writes to the process's own stdout and stderr, including
// child processes such as `docker build` or a hook, becomes log events, and
// the real files come back afterwards.
func TestCaptureFileTurnsOutputIntoLogEvents(t *testing.T) {
	var out bytes.Buffer
	w := &eventWriter{enc: json.NewEncoder(&out)}
	origOut, origErr := os.Stdout, os.Stderr
	_, stopOut, err := captureFile(&os.Stdout, w, "stdout")
	if err != nil {
		t.Fatal(err)
	}
	_, stopErr, err := captureFile(&os.Stderr, w, "stderr")
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(os.Stdout, "from qifa")
	cmd := exec.Command("sh", "-c", "echo from child; echo child error >&2")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	stopOut()
	stopErr()
	if os.Stdout != origOut || os.Stderr != origErr {
		t.Fatal("stdout/stderr not restored")
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var e RunEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("not JSON: %q", line)
		}
		got = append(got, e.Type+" "+e.Stream+" "+e.Line)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{"log stdout from qifa", "log stdout from child", "log stderr child error"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}
