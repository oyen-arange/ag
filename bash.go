package tools

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

func registerBash(r *Registry) {
	r.Register(&Tool{
		Name: "bash",
		Description: "Run a shell command in the project directory (build, test, git, install packages, ...). " +
			"Output is streamed and returned together with the exit code. Commands have a timeout " +
			"(default 120s, max 600s); never start long-running servers in the foreground.",
		Parameters: schema(map[string]any{
			"command": prop("string", "The shell command to run"),
			"timeout": prop("integer", "Timeout in seconds (default 120, max 600)"),
		}, "command"),
		Check: func(a Args, env *Env) Check {
			cmd := a.String("command")
			if reason := blockedReason(cmd); reason != "" {
				return Check{Blocked: reason}
			}
			if isReadOnlyCommand(cmd) {
				return Check{}
			}
			return Check{
				NeedsApproval: true,
				Title:         "Run shell command",
				Preview:       fmt.Sprintf("$ %s\n\n(in %s)", cmd, env.Cwd),
			}
		},
		Run: runBash,
	})
}

// catastrophic commands are refused even in --yolo mode.
var catastrophic = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`\brm\s+(-[a-zA-Z]*\s+)*-[a-zA-Z]*[rR][a-zA-Z]*\s+(-[a-zA-Z]+\s+)*(/|/\*|~|~/|~/\*|\$HOME|\$HOME/\*)(\s|$)`), "recursive delete of the root or home directory"},
	{regexp.MustCompile(`\brm\s+.*--no-preserve-root`), "rm --no-preserve-root"},
	{regexp.MustCompile(`:\s*\(\s*\)\s*\{.*:\s*\|\s*:.*\}`), "fork bomb"},
	{regexp.MustCompile(`\bmkfs(\.\w+)?\b`), "formatting a filesystem"},
	{regexp.MustCompile(`\bdd\b[^|;&]*\bof=/dev/(sd|hd|nvme|vd|disk|mmcblk)`), "writing directly to a disk device"},
	{regexp.MustCompile(`>\s*/dev/(sd|hd|nvme|vd|disk|mmcblk)`), "redirecting output to a disk device"},
	{regexp.MustCompile(`\b(curl|wget)\b[^|;&]*\|\s*(sudo\s+)?(ba|z|da)?sh\b`), "piping a download straight into a shell"},
	{regexp.MustCompile(`\bchmod\s+(-[a-zA-Z]+\s+)*[0-7]{3,4}\s+/(\s|$)`), "changing permissions of the root directory"},
}

func blockedReason(cmd string) string {
	for _, c := range catastrophic {
		if c.re.MatchString(cmd) {
			return "refused for safety (" + c.reason + "). Run it yourself in a terminal if you really intend to."
		}
	}
	return ""
}

var safeCommands = map[string]bool{
	"ls": true, "pwd": true, "cat": true, "head": true, "tail": true, "wc": true, "echo": true,
	"which": true, "whoami": true, "date": true, "uname": true, "tree": true, "stat": true,
	"file": true, "grep": true, "rg": true, "diff": true, "du": true, "df": true, "basename": true,
	"dirname": true, "sort": true, "uniq": true, "true": true, "false": true,
}

var safeGit = map[string]bool{
	"status": true, "log": true, "diff": true, "show": true, "ls-files": true, "rev-parse": true, "blame": true,
}

// isReadOnlyCommand is deliberately conservative: only simple chains of
// well-known read-only commands skip the approval prompt.
func isReadOnlyCommand(cmd string) bool {
	if strings.ContainsAny(cmd, "><`\n") || strings.Contains(cmd, "$(") {
		return false
	}
	norm := strings.NewReplacer("&&", "|", "||", "|", ";", "|").Replace(cmd)
	if strings.Contains(norm, "&") {
		return false
	}
	seen := false
	for _, seg := range strings.Split(norm, "|") {
		fields := strings.Fields(seg)
		if len(fields) == 0 {
			continue
		}
		seen = true
		switch fields[0] {
		case "git":
			if len(fields) < 2 || !safeGit[fields[1]] {
				return false
			}
		default:
			if !safeCommands[fields[0]] {
				return false
			}
		}
	}
	return seen
}

// streamWriter collects output (bounded) and forwards chunks to the UI.
type streamWriter struct {
	mu      sync.Mutex
	buf     []byte
	dropped int
	stream  func(string)
}

const maxCapture = 1 << 20

func (w *streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if room := maxCapture - len(w.buf); room > 0 {
		if len(p) <= room {
			w.buf = append(w.buf, p...)
		} else {
			w.buf = append(w.buf, p[:room]...)
			w.dropped += len(p) - room
		}
	} else {
		w.dropped += len(p)
	}
	w.mu.Unlock()
	if w.stream != nil {
		w.stream(string(p))
	}
	return len(p), nil
}

func runBash(ctx context.Context, a Args, env *Env) (string, error) {
	command := strings.TrimSpace(a.String("command"))
	if command == "" {
		return "", errors.New("command is required")
	}
	timeout := a.Int("timeout", 120)
	if timeout < 1 {
		timeout = 120
	}
	if timeout > 600 {
		timeout = 600
	}
	tctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	var c *exec.Cmd
	if runtime.GOOS == "windows" {
		c = exec.CommandContext(tctx, "cmd", "/C", command)
	} else if _, err := exec.LookPath("bash"); err == nil {
		c = exec.CommandContext(tctx, "bash", "-c", command)
	} else {
		c = exec.CommandContext(tctx, "sh", "-c", command)
	}
	c.Dir = env.Cwd
	c.WaitDelay = 3 * time.Second
	setProcAttrs(c)

	w := &streamWriter{stream: env.Stream}
	c.Stdout = w
	c.Stderr = w

	runErr := c.Run()

	w.mu.Lock()
	out := string(w.buf)
	dropped := w.dropped
	w.mu.Unlock()
	out = truncateMiddle(out, 30000)
	if dropped > 0 {
		out += fmt.Sprintf("\n… [%d more bytes of output discarded]", dropped)
	}

	switch {
	case ctx.Err() != nil:
		out += "\n[interrupted by user]"
	case errors.Is(tctx.Err(), context.DeadlineExceeded):
		out += fmt.Sprintf("\n[command timed out after %ds and was killed]", timeout)
	case runErr != nil:
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			out += fmt.Sprintf("\n[exit code: %d]", ee.ExitCode())
		} else {
			out += fmt.Sprintf("\n[failed to run: %v]", runErr)
		}
	}
	out = strings.TrimLeft(out, "\n")
	if strings.TrimSpace(out) == "" {
		out = "(no output, exit code 0)"
	}
	return out, nil
}
