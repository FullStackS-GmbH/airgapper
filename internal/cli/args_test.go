package cli

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
)

// runRoot executes the real command tree with args and returns its combined
// output and error.
func runRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCmd("v", "c", "d")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append([]string{}, args...)) // never nil: nil makes cobra read os.Args
	err := cmd.Execute()
	return out.String(), err
}

// A mistyped subcommand exited 1 (root) or printed help and exited 0 (helm),
// so a typo in a CI pipeline could "succeed"; stray arguments to a leaf command
// were silently ignored. All are usage errors: exit code 2.
func TestUnknownCommandsAndStrayArgumentsAreUsageErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"syncc"}, []string{`unknown command "syncc" for "airgapper"`, `did you mean "sync"?`}},
		{[]string{"--debug", "syncc", "--config", "x"}, []string{`unknown command "syncc"`}},
		{[]string{"helm", "imagess"}, []string{`unknown command "imagess" for "airgapper helm"`, `did you mean "images"?`}},
		{[]string{"helm", "image", "--config", "x"}, []string{`unknown command "image" for "airgapper helm"`, `did you mean "images"?`}},
		{[]string{"sync", "extra"}, []string{`unexpected argument "extra" for "airgapper sync"`}},
		{[]string{"sync", "--config", "x", "--", "extra"}, []string{`unexpected argument "extra"`}},
		{[]string{"validate", "x"}, []string{`unexpected argument "x" for "airgapper validate"`}},
		{[]string{"version", "x"}, []string{`unexpected argument "x" for "airgapper version"`}},
		{[]string{"helm", "images", "x"}, []string{`unexpected argument "x" for "airgapper helm images"`}},
	} {
		t.Run(tc.args[0]+"/"+tc.args[len(tc.args)-1], func(t *testing.T) {
			t.Parallel()
			_, err := runRoot(t, tc.args...)
			assert.Equal(t, 2, ExitCode(err), "args %v: err=%v", tc.args, err)
			for _, want := range tc.want {
				assert.ErrorContains(t, err, want)
			}
		})
	}
}

// A group command without a subcommand asks for help: it prints help and
// succeeds, the same as --help.
func TestGroupCommandsWithoutSubcommandPrintHelp(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "airgapper [command]"},
		{[]string{"helm"}, "airgapper helm [command]"},
		{[]string{"--help"}, "airgapper [command]"},
		{[]string{"helm", "--help"}, "airgapper helm [command]"},
		// go run ./cmd/airgapper -- --help passes "--" through to the binary.
		{[]string{"--", "--help"}, "airgapper [command]"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			out, err := runRoot(t, tc.args...)
			assert.NoError(t, err, "args %v", tc.args)
			assert.Contains(t, out, tc.want)
		})
	}
}

func TestVersionStillRuns(t *testing.T) {
	t.Parallel()

	out, err := runRoot(t, "version")
	assert.NoError(t, err)
	assert.Contains(t, out, "airgapper version v")
}
