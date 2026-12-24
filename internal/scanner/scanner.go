// Package scanner implements the domain.Scanner interface by executing external
// commands. It substitutes artifact metadata into a command template and
// interprets the process exit code to determine pass/fail.
package scanner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/fullstacks-gmbh/airgapper/internal/config"
	"github.com/fullstacks-gmbh/airgapper/internal/domain"
)

// defaultTimeout is the fallback command timeout when none is configured.
const defaultTimeout = 300 * time.Second

// CommandScanner executes an external command to scan artifacts. It implements
// the domain.Scanner interface. The command string may contain placeholders
// that are substituted with artifact metadata before execution.
type CommandScanner struct {
	// name is the scanner identifier, matching the scanner_ref in config.
	name string

	// command is the command template with placeholders for substitution.
	command string

	// successCode is the expected process exit code indicating a passing scan.
	successCode int

	// timeout is the maximum duration the scanner command is allowed to run.
	timeout time.Duration
}

// Ensure CommandScanner implements domain.Scanner at compile time.
var _ domain.Scanner = (*CommandScanner)(nil)

// New creates a CommandScanner with the given name, command template, expected
// success exit code, and timeout duration.
func New(name, command string, successCode int, timeout time.Duration) *CommandScanner {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &CommandScanner{
		name:        name,
		command:     command,
		successCode: successCode,
		timeout:     timeout,
	}
}

// NewFromConfig creates a map of scanner name to domain.Scanner from a slice
// of config.ScannerConfig definitions. Each scanner is keyed by its Name field
// for fast lookup when processing resources.
func NewFromConfig(configs []config.ScannerConfig) map[string]domain.Scanner {
	scanners := make(map[string]domain.Scanner, len(configs))
	for _, sc := range configs {
		timeout := time.Duration(sc.Timeout) * time.Second
		scanners[sc.Name] = New(sc.Name, sc.Command, sc.SuccessCode, timeout)
	}
	return scanners
}

// Name returns the scanner identifier.
func (cs *CommandScanner) Name() string {
	return cs.name
}

// Scan executes the configured command against the given artifact reference.
// It substitutes placeholders in the command template, runs the command with
// a timeout context, and returns a ScanResult based on the process exit code.
//
// Scan returns a Go error, and does not report a failed scan, when the command
// cannot be run at all: a placeholder value is unsafe to substitute (see
// ErrUnsafeValue), the binary cannot be found, or the timeout or ctx ended the
// run. If the command runs but exits with an unexpected code, Scan returns a
// ScanResult with Passed=false and a nil error.
func (cs *CommandScanner) Scan(ctx context.Context, artifact domain.ArtifactRef) (*domain.ScanResult, error) {
	// Split the template into arguments first, honoring quotes so a configured
	// command like `trivy image "{source}"` survives spaces in a quoted arg.
	// Placeholders are substituted afterwards, inside each argument: values such
	// as a chart version from a remote index.yaml are untrusted, and quotes or
	// spaces in them must not be able to add arguments.
	args := splitArgs(cs.command)
	if len(args) == 0 {
		return nil, fmt.Errorf("scanner %q: empty command", cs.name)
	}
	values := placeholderValues(artifact)
	if err := cs.checkValues(values); err != nil {
		return nil, err
	}
	pairs := make([]string, 0, 2*len(values))
	env := os.Environ()
	for _, v := range values {
		pairs = append(pairs, v.placeholder, v.value)
		env = append(env, v.env+"="+v.value)
	}
	replacer := strings.NewReplacer(pairs...)
	for i, a := range args {
		args[i] = replacer.Replace(a)
	}

	// Create a timeout-bounded context for the command execution.
	cmdCtx, cancel := context.WithTimeout(ctx, cs.timeout)
	defer cancel()

	// Build and execute the command. The scanner runs in its own process group
	// where the platform has them, and the whole group is killed when cmdCtx
	// ends, so a wrapper script's children cannot outlive the timeout.
	// WaitDelay bounds the wait for output pipes a surviving child still holds.
	cmd := exec.CommandContext(cmdCtx, args[0], args[1:]...)
	cmd.Env = env
	cmd.WaitDelay = waitDelay
	killProcessGroupOnCancel(cmd)

	stdout, stderr := &cappedBuffer{max: maxCapturedOutput}, &cappedBuffer{max: maxCapturedOutput}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	if err != nil && cmdCtx.Err() != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("scanner %q: interrupted: %w", cs.name, ctxErr)
		}
		return nil, fmt.Errorf("scanner %q: timed out after %s: %w", cs.name, cs.timeout, cmdCtx.Err())
	}
	// The scanner exited with success, but a process it started kept the output
	// pipes open past WaitDelay; the verdict is the exit code all the same.
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}

	// Determine the exit code.
	exitCode := 0
	if err != nil {
		// Check if this is an ExitError (command ran but returned non-zero).
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			// The command could not be executed at all (binary not found, etc.).
			return nil, fmt.Errorf("scanner %q: execute command: %w", cs.name, err)
		}
	}

	result := &domain.ScanResult{
		Passed:      exitCode == cs.successCode,
		Output:      stdout.String(),
		ErrorOutput: stderr.String(),
		ExitCode:    exitCode,
	}

	return result, nil
}

// waitDelay is how long Scan waits for the output pipes to close once the
// scanner exited or was killed.
const waitDelay = 5 * time.Second

// maxCapturedOutput caps how much of each output stream is kept in memory.
const maxCapturedOutput = 64 << 10

// cappedBuffer keeps the first max bytes written and discards the rest, so a
// chatty scanner cannot grow memory without bound. Write always reports the
// full length so the command is never blocked or failed by the cap.
//
// The buffer is a named field, not embedded: embedding would promote
// bytes.Buffer.ReadFrom, which io.Copy prefers over Write and so skips the cap.
type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string { return b.buf.String() }

// ErrUnsafeValue reports a placeholder value that Scan refuses to substitute
// into the command.
var ErrUnsafeValue = errors.New("unsafe placeholder value")

// placeholderValue is one placeholder of the command template, its value for
// the artifact, and the environment variable that also carries the value.
type placeholderValue struct {
	placeholder string
	env         string
	value       string
}

// placeholderValues returns the placeholders and their values for artifact.
func placeholderValues(artifact domain.ArtifactRef) []placeholderValue {
	return []placeholderValue{
		{placeholder: "{registry}", env: "AIRGAPPER_SCAN_REGISTRY", value: artifact.Registry},
		{placeholder: "{repository}", env: "AIRGAPPER_SCAN_REPOSITORY", value: artifact.Repository},
		{placeholder: "{tag}", env: "AIRGAPPER_SCAN_TAG", value: artifact.Version},
		{placeholder: "{source}", env: "AIRGAPPER_SCAN_SOURCE", value: artifact.FullRef()},
		{placeholder: "{digest}", env: "AIRGAPPER_SCAN_DIGEST", value: artifact.Digest},
		{placeholder: "{type}", env: "AIRGAPPER_SCAN_TYPE", value: artifact.Type.String()},
	}
}

// checkValues rejects the value of every placeholder used in the command that
// is unsafe to substitute. Versions come from remote listings: a git ref may
// legally hold "$(...)", ";" or a backtick, which a template such as
// `sh -c "scan {tag}"` would execute, and a leading "-" turns a value into an
// option. The error names the placeholder but not the untrusted value.
func (cs *CommandScanner) checkValues(values []placeholderValue) error {
	for _, v := range values {
		if strings.Contains(cs.command, v.placeholder) && !safeValue(v.value) {
			return fmt.Errorf("scanner %q: value of %s may only contain letters, digits and . _ / + @ : %% ~ = , - and must not start with -; "+
				"use the environment variable %s instead: %w", cs.name, v.placeholder, v.env, ErrUnsafeValue)
		}
	}
	return nil
}

// safeValue reports whether s consists only of ASCII letters, digits and
// . _ / + @ : % ~ = , - and does not start with "-". None of these characters
// can run code or end a word in a POSIX shell (or zsh); they keep URL-encoded
// paths (Azure DevOps "My%20Project"), Bitbucket user repositories ("~user")
// and query-like values usable. Deliberately excluded: "#", which at the start
// of a word comments out the rest of the command (dropping a scanner's
// "--exit-code 1"), and parentheses, which zsh glob qualifiers such as
// ".(e:cmd:)" turn into code execution.
func safeValue(s string) bool {
	if strings.HasPrefix(s, "-") {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("._/+@:%~=,-", r):
		default:
			return false
		}
	}
	return true
}

// splitArgs splits a command string into arguments, honoring single and double
// quotes and backslash escapes so that a quoted argument containing spaces
// survives as one token. It is a small shell-like tokenizer, not a full shell:
// it performs no variable/glob expansion.
func splitArgs(s string) []string {
	var (
		args    []string
		cur     strings.Builder
		inArg   bool
		quote   rune // 0, '\'' or '"'
		escaped bool
	)
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			inArg = true
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
			inArg = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inArg = true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if inArg {
				args = append(args, cur.String())
				cur.Reset()
				inArg = false
			}
		default:
			cur.WriteRune(r)
			inArg = true
		}
	}
	if inArg {
		args = append(args, cur.String())
	}
	return args
}
