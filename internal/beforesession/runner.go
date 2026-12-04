// Package beforesession runs session.before_script in the local checkout
// and returns launch values for the CLI start paths that opt into it.
package beforesession

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/revyl/cli/internal/analytics"
	"github.com/revyl/cli/internal/auth"
	"github.com/revyl/cli/internal/config"
	"github.com/revyl/cli/internal/repoprocess"
	"github.com/revyl/cli/internal/ui"
)

var maxCapturedOutputBytes = 1 << 20
var outputDrainGrace = 5 * time.Second

const (
	maxStderrTailLines = 20
	maxStderrTailBytes = 2048
)

var launchEnvKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

var terminalEscapePattern = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)?|[@-Z\\-_])`)

const (
	minHiddenValueLength        = 4
	hiddenValueStderrLine       = "(a line that repeats a value the script printed is not shown)"
	hiddenKeyStderrLine         = "(a line that holds a Revyl credential is not shown)"
	hiddenControlCredentialLine = "(a line with terminal control characters and a credential is not shown)"
	stderrWithheldForStdout     = "(stderr is not shown: stdout passed 1MiB, so the values it printed are unknown)"
)

// Error describes a setup failure for CLI output and persisted status.
// Run's errors never carry stdout or values; they may name paths and keys and
// carry the tail of a failed script's stderr with credentials redacted.
type Error struct {
	Reason     string
	StderrTail string
	Hint       string
}

func (e *Error) Error() string {
	var message strings.Builder
	message.WriteString(e.Reason)
	if e.StderrTail != "" {
		message.WriteString("\nScript stderr (last lines; --debug prints all of it):")
		for _, line := range strings.Split(e.StderrTail, "\n") {
			message.WriteString("\n  ")
			message.WriteString(line)
		}
	}
	if e.Hint != "" {
		message.WriteString("\n")
		message.WriteString(e.Hint)
	}
	return message.String()
}

// Result carries launch values for one session, not organization variables.
type Result struct {
	Values map[string]string
}

// Run executes the configured script in the Revyl project directory under the
// caller's context and a script timeout. A nil or blank script is a no-op.
// Callers must abort preparation on *Error rather than boot without the values.
func Run(ctx context.Context, repoRoot string, cfg *config.AuthoredBeforeScript) (Result, error) {
	script := authoredScriptPath(cfg)
	if script == "" {
		return Result{}, nil
	}

	scriptPath, err := resolveScriptPath(repoRoot, script)
	if err != nil {
		return Result{}, err
	}

	runCtx, cancel := context.WithTimeout(ctx, authoredScriptTimeout(cfg))
	defer cancel()

	var stdout bytes.Buffer
	stderr := &tailWriter{limit: maxCapturedOutputBytes}
	stdoutWriter := &limitedWriter{buf: &stdout, remaining: maxCapturedOutputBytes}
	cmd := exec.CommandContext(runCtx, scriptPath)
	cmd.Dir = repoRoot
	cmd.Env = repoprocess.Environment(os.Environ())
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderr
	// A surviving descendant can hold the output pipes open after cancellation.
	cmd.WaitDelay = outputDrainGrace

	runErr := cmd.Run()
	if runErr != nil {
		return Result{}, runFailure(runCtx, ctx, script, runErr, stderr, printedValues(stdout.String(), stdoutWriter.truncated))
	}

	// Truncation can cut mid KEY=VALUE line; accepting the partial capture
	// would apply a corrupted secret. Fail closed instead.
	if stdoutWriter.truncated {
		return Result{}, &Error{
			Reason: fmt.Sprintf(
				"session.before_script %q produced more than 1MiB of stdout",
				script,
			),
		}
	}

	values, err := parseValues(stdout.String(), script)
	if err != nil {
		return Result{}, err
	}
	return Result{Values: values}, nil
}

func authoredScriptPath(cfg *config.AuthoredBeforeScript) string {
	if cfg == nil || cfg.ScriptPath == nil {
		return ""
	}
	return strings.TrimSpace(*cfg.ScriptPath)
}

func authoredScriptTimeout(cfg *config.AuthoredBeforeScript) time.Duration {
	timeoutSeconds := config.DefaultBeforeSessionTimeoutSeconds
	if cfg != nil && cfg.TimeoutSeconds != nil && *cfg.TimeoutSeconds > 0 {
		timeoutSeconds = *cfg.TimeoutSeconds
	}
	return time.Duration(timeoutSeconds) * time.Second
}

func resolveScriptPath(projectRoot, script string) (string, error) {
	trimmed := strings.TrimSpace(script)
	candidate := trimmed
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(projectRoot, candidate)
	}

	// Symlinks are resolved on both sides before comparison so a link inside
	// the worktree cannot point the runner at a file outside it.
	realProjectRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		return "", &Error{Reason: "session.before_script could not resolve the repository root"}
	}
	containmentRoot, err := gitWorktreeRoot(realProjectRoot)
	if err != nil {
		return "", &Error{Reason: "session.before_script could not resolve the repository root"}
	}
	realScript, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", &Error{
			Reason: fmt.Sprintf("session.before_script %q was not found in the repository", trimmed),
		}
	}

	if realScript != containmentRoot && !strings.HasPrefix(realScript, containmentRoot+string(filepath.Separator)) {
		return "", &Error{
			Reason: fmt.Sprintf("session.before_script %q resolves outside the repository", trimmed),
		}
	}

	info, err := os.Stat(realScript)
	if err != nil {
		return "", &Error{
			Reason: fmt.Sprintf("session.before_script %q was not found in the repository", trimmed),
		}
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return "", &Error{
			Reason: fmt.Sprintf("session.before_script %q is not a regular file", trimmed),
		}
	}
	// Windows file modes do not carry Unix execute bits, so enforcing 0o111
	// there rejects every script. Host-native executability is left to exec.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return "", &Error{
			Reason: fmt.Sprintf("session.before_script %q is not executable (chmod +x it)", trimmed),
		}
	}

	return realScript, nil
}

// gitWorktreeRoot walks up from projectRoot looking for a `.git` entry and
// returns that directory. When none is found, projectRoot is returned so
// containment falls back to the Revyl project root.
//
// Parameters:
//   - projectRoot: Absolute, symlink-resolved Revyl project root.
//
// Returns:
//   - string: Absolute containment root for before_session scripts.
//   - error: Always nil today; reserved for future resolution failures.
func gitWorktreeRoot(projectRoot string) (string, error) {
	current := projectRoot
	for {
		gitPath := filepath.Join(current, ".git")
		if _, err := os.Stat(gitPath); err == nil {
			return current, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return projectRoot, nil
		}
		current = parent
	}
}

// runFailure omits the original process error and stdout. It keeps the tail
// of stderr, redacted, and prints all of it under --debug.
func runFailure(runCtx, parentCtx context.Context, script string, err error, stderrCapture *tailWriter, printed printedOutput) error {
	stderr := redactScriptOutput(stderrCapture.String(), stderrCapture.dropped, printed)
	if stderr != "" {
		scope := "stderr"
		if stderrCapture.dropped {
			scope = "stderr, last 1MiB"
		}
		ui.PrintDebug("session.before_script %q %s:\n%s", script, scope, stderr)
	}

	switch {
	case parentCtx.Err() != nil:
		return &Error{Reason: fmt.Sprintf("session.before_script %q was cancelled", script)}
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		return &Error{
			Reason:     fmt.Sprintf("session.before_script %q timed out", script),
			StderrTail: stderrTail(stderr),
		}
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return &Error{
			Reason:     fmt.Sprintf("session.before_script %q failed (exit %d)", script, exitErr.ExitCode()),
			StderrTail: stderrTail(stderr),
			Hint:       concealedAPIKeyHint(),
		}
	}
	return &Error{Reason: fmt.Sprintf("session.before_script %q could not be run", script)}
}

// printedOutput holds the launch values the script printed on stdout, in the
// form stderr is compared in, or unknown when stdout overflowed its capture.
type printedOutput struct {
	values  []string
	unknown bool
}

func printedValues(stdout string, truncated bool) printedOutput {
	if truncated {
		return printedOutput{unknown: true}
	}
	var printed printedOutput
	for _, raw := range strings.Split(stdout, "\n") {
		key, value, found := strings.Cut(strings.TrimSuffix(raw, "\r"), "=")
		if !found || !launchEnvKeyPattern.MatchString(key) {
			continue
		}
		if plain := withoutTerminalControls(value, ""); len(plain) >= minHiddenValueLength {
			printed.values = append(printed.values, plain)
		}
	}
	return printed
}

// redactScriptOutput hides every whole stderr line that could expose a
// secret and removes terminal controls from the rest. Hiding a line rather
// than editing it fails closed, because a terminal control or a credential
// pattern can split a value so that the rest of it no longer matches.
//
// Each line is compared in two forms: with terminal controls removed, which
// rejoins a value or key split by them, and with them replaced by spaces,
// which keeps the word boundaries the credential patterns need and is the
// form shown. Blank lines are dropped so a credential key and its value are
// at most one line apart, which the adjacent-line check below covers.
func redactScriptOutput(output string, startsMidLine bool, printed printedOutput) string {
	if strings.TrimSpace(output) == "" {
		return ""
	}
	if printed.unknown {
		return stderrWithheldForStdout
	}
	raw := strings.Split(output, "\n")
	if startsMidLine && len(raw) > 1 {
		raw = raw[1:]
	}

	var lines []stderrLine
	for _, line := range raw {
		spaced := strings.TrimRight(withoutTerminalControls(line, " "), " ")
		if strings.TrimSpace(spaced) == "" {
			continue
		}
		joined := withoutTerminalControls(line, "")
		lines = append(lines, stderrLine{
			joined:   joined,
			shown:    shownStderrLine(joined, spaced, printed.values),
			controls: joined != spaced,
		})
	}
	for i := 0; i+1 < len(lines); i++ {
		if !lines[i].controls && !lines[i+1].controls {
			continue
		}
		pair := lines[i].joined + "\n" + lines[i+1].joined
		if analytics.RedactCredentials(pair) != pair {
			lines[i].shown = hiddenControlCredentialLine
			lines[i+1].shown = hiddenControlCredentialLine
		}
	}

	shown := make([]string, len(lines))
	for i, line := range lines {
		shown[i] = line.shown
	}
	return strings.TrimRight(analytics.RedactCredentials(strings.Join(shown, "\n")), " \t\r\n")
}

type stderrLine struct {
	joined   string
	shown    string
	controls bool
}

// shownStderrLine returns the spaced form of a line, or the note that
// replaces it when either form holds a secret.
func shownStderrLine(joined, spaced string, printedValues []string) string {
	for _, form := range []string{joined, spaced} {
		if repoprocess.RedactConcealedValues(form) != form {
			return hiddenKeyStderrLine
		}
		for _, value := range printedValues {
			if strings.Contains(form, value) {
				return hiddenValueStderrLine
			}
		}
	}
	if joined != spaced && analytics.RedactCredentials(joined) != joined {
		return hiddenControlCredentialLine
	}
	return spaced
}

func withoutTerminalControls(text, replacement string) string {
	text = terminalEscapePattern.ReplaceAllString(text, replacement)
	return strings.Map(func(r rune) rune {
		if r == '\t' || !unicode.IsControl(r) {
			return r
		}
		if replacement == "" {
			return -1
		}
		return ' '
	}, text)
}

func stderrTail(stderr string) string {
	lines := strings.Split(stderr, "\n")
	if len(lines) > maxStderrTailLines {
		lines = lines[len(lines)-maxStderrTailLines:]
	}
	tail := strings.Join(lines, "\n")
	if len(tail) > maxStderrTailBytes {
		tail = strings.ToValidUTF8(tail[len(tail)-maxStderrTailBytes:], "")
	}
	return strings.TrimLeft(tail, "\n")
}

// concealedAPIKeyHint explains the failure a nested revyl command meets when
// the only credential is REVYL_API_KEY, which repository code never receives.
func concealedAPIKeyHint() string {
	if _, configured := auth.EnvironmentAPIKey(); !configured {
		return ""
	}
	if saved, err := auth.NewManager().GetFileCredentials(); err == nil && saved != nil && saved.HasValidAuth() {
		return ""
	}
	return "session.before_script runs without REVYL_API_KEY, so a revyl command in it uses the saved sign-in instead. " +
		"If the script runs revyl, save one first: printf '%s\\n' \"$REVYL_API_KEY\" | revyl auth login --api-key"
}

// parseValues ignores unrecognized lines; errors for recognized assignments
// name the key but omit its value.
func parseValues(stdout, script string) (map[string]string, error) {
	var values map[string]string

	for _, raw := range strings.Split(stdout, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		separator := strings.Index(line, "=")
		if separator < 0 {
			continue
		}
		key := line[:separator]
		if !launchEnvKeyPattern.MatchString(key) {
			continue
		}

		value := line[separator+1:]
		if value == "" {
			return nil, &Error{
				Reason: fmt.Sprintf(
					"session.before_script %q printed %s with an empty value",
					script, key,
				),
			}
		}
		if _, duplicate := values[key]; duplicate {
			return nil, &Error{
				Reason: fmt.Sprintf(
					"session.before_script %q printed %s more than once",
					script, key,
				),
			}
		}
		if values == nil {
			values = make(map[string]string)
		}
		values[key] = value
	}

	return values, nil
}

// tailWriter keeps the last limit bytes written to it, so a failing script's
// final output survives however much it printed before.
type tailWriter struct {
	buf     []byte
	limit   int
	dropped bool
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if len(w.buf) > 2*w.limit {
		w.buf = append(w.buf[:0], w.buf[len(w.buf)-w.limit:]...)
		w.dropped = true
	}
	return len(p), nil
}

func (w *tailWriter) String() string {
	if len(w.buf) > w.limit {
		w.buf = w.buf[len(w.buf)-w.limit:]
		w.dropped = true
	}
	return strings.ToValidUTF8(string(w.buf), "")
}

type limitedWriter struct {
	buf       *bytes.Buffer
	remaining int
	truncated bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.remaining <= 0 {
		w.truncated = true
		return len(p), nil
	}
	chunk := p
	if len(chunk) > w.remaining {
		chunk = chunk[:w.remaining]
		w.truncated = true
	}
	w.buf.Write(chunk)
	w.remaining -= len(chunk)
	return len(p), nil
}
