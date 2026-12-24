// Package cli defines the Cobra command tree for the Universal Airgapper CLI.
// It wires together configuration loading, credential resolution, transport
// creation, and the sync engine.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/fullstacks-gmbh/airgapper/internal/transport/retry"
)

// envPrefix is prepended to the name of every environment variable the CLI
// reads.
const envPrefix = "AIRGAPPER_"

// usageError marks an error caused by how the tool was invoked or configured —
// bad flags, missing or invalid configuration — as opposed to a failure while
// syncing. main exits with code 2 for these.
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

// usage marks err as a usage or configuration error.
func usage(err error) error { return &usageError{err: err} }

// ExitCode maps an error returned by the root command to the process exit
// code: 0 for none, 2 for usage or configuration errors, 1 otherwise.
func ExitCode(err error) int {
	var u *usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &u):
		return 2
	default:
		return 1
	}
}

// rawFlag resolves a single setting to its string form. An explicitly provided
// command-line flag wins; otherwise the environment variable is used; otherwise
// the flag's default. The second return value reports whether the value came
// from the environment, so callers parsing non-string types can name the source
// in their error message.
func rawFlag(cmd *cobra.Command, name, env string) (string, bool) {
	f := cmd.Flags().Lookup(name)
	if f == nil {
		return "", false
	}
	if !f.Changed {
		if v, ok := os.LookupEnv(envPrefix + env); ok {
			return v, true
		}
	}
	return f.Value.String(), false
}

// stringFlag resolves a string setting from flag or environment.
func stringFlag(cmd *cobra.Command, name, env string) string {
	v, _ := rawFlag(cmd, name, env)
	return v
}

// boolFlag resolves a boolean setting from flag or environment. An
// unparseable environment value is an error rather than a silent false.
func boolFlag(cmd *cobra.Command, name, env string) (bool, error) {
	v, fromEnv := rawFlag(cmd, name, env)
	b, err := strconv.ParseBool(v)
	if err != nil {
		if fromEnv {
			return false, usage(fmt.Errorf("%s%s=%q is not a boolean", envPrefix, env, v))
		}
		return false, usage(fmt.Errorf("--%s=%q is not a boolean", name, v))
	}
	return b, nil
}

// intFlag resolves an integer setting from flag or environment. An unparseable
// environment value is an error rather than a silent zero.
func intFlag(cmd *cobra.Command, name, env string) (int, error) {
	v, fromEnv := rawFlag(cmd, name, env)
	n, err := strconv.Atoi(v)
	if err != nil {
		if fromEnv {
			return 0, usage(fmt.Errorf("%s%s=%q is not an integer", envPrefix, env, v))
		}
		return 0, usage(fmt.Errorf("--%s=%q is not an integer", name, v))
	}
	return n, nil
}

// withRunTimeout derives a context bounded by the --timeout flag (seconds).
// A value of 0 disables the timeout and returns a no-op cancel. Callers must
// defer the returned cancel.
func withRunTimeout(cmd *cobra.Command) (context.Context, context.CancelFunc, error) {
	sec, err := intFlag(cmd, "timeout", "TIMEOUT")
	if err != nil {
		return nil, nil, err
	}
	if sec > 0 {
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Duration(sec)*time.Second)
		return ctx, cancel, nil
	}
	return cmd.Context(), func() {}, nil
}

// retryPolicy reads --retry-attempts and --retry-delay (or their environment
// variables) into a retry policy.
func retryPolicy(cmd *cobra.Command) (retry.Policy, error) {
	attempts, err := intFlag(cmd, "retry-attempts", "RETRY_ATTEMPTS")
	if err != nil {
		return retry.Policy{}, err
	}
	delay, err := intFlag(cmd, "retry-delay", "RETRY_DELAY")
	if err != nil {
		return retry.Policy{}, err
	}
	if attempts < 1 {
		return retry.Policy{}, usage(errors.New("--retry-attempts must be at least 1"))
	}
	if delay < 0 {
		return retry.Policy{}, usage(errors.New("--retry-delay must not be negative"))
	}
	return retry.Policy{Attempts: attempts, BaseDelay: time.Duration(delay) * time.Second}, nil
}

// outputFormat reads --output (or AIRGAPPER_OUTPUT): "text" or "json".
func outputFormat(cmd *cobra.Command) (string, error) {
	format := stringFlag(cmd, "output", "OUTPUT")
	if format != "text" && format != "json" {
		return "", usage(fmt.Errorf("--output must be text or json, got %q", format))
	}
	return format, nil
}

// NewRootCmd creates the root command with all subcommands registered. The
// version, commit, and date parameters are typically injected via ldflags at
// build time.
func NewRootCmd(version, commit, date string) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "airgapper",
		Short:         "Universal Airgapper -- sync artifacts across registries",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usage(err) })

	// Persistent flags available to all subcommands. Each has a matching
	// AIRGAPPER_* environment variable; see rawFlag for the precedence rules.
	pflags := cmd.PersistentFlags()
	pflags.StringP("config", "c", "", "Path to config file or folder (env: AIRGAPPER_CONFIG)")
	pflags.String("credentials", "", "Path to credentials file or folder (env: AIRGAPPER_CREDENTIALS)")
	pflags.BoolP("debug", "d", false, "Enable debug logging (env: AIRGAPPER_DEBUG)")
	pflags.Bool("dry-run", false, "Disable all write/push operations (env: AIRGAPPER_DRY_RUN)")
	pflags.String("log-format", "json", "Log format: json or text (env: AIRGAPPER_LOG_FORMAT)")
	pflags.String("dry-run-log", "", "Path for dry-run log file, default auto-generated (env: AIRGAPPER_DRY_RUN_LOG)")
	pflags.Int("timeout", 0, "Overall run timeout in seconds, 0 = no timeout (env: AIRGAPPER_TIMEOUT)")
	pflags.Int("retry-attempts", 3, "Tries per network operation including the first, 1 = no retry (env: AIRGAPPER_RETRY_ATTEMPTS)")
	pflags.Int("retry-delay", 2, "Seconds to wait before the first retry, doubled for each further retry (env: AIRGAPPER_RETRY_DELAY)")

	// Register subcommands.
	cmd.AddCommand(newSyncCmd())
	cmd.AddCommand(newValidateCmd())
	cmd.AddCommand(newVersionCmd(version, commit, date))
	cmd.AddCommand(newHelmCmd())

	// A mistyped subcommand or a stray argument is a usage error (exit 2), not
	// a silent success or a general failure.
	asGroup(cmd)
	requireNoArgs(cmd)

	return cmd
}

// asGroup makes cmd, a command that only groups subcommands, reject an unknown
// subcommand or any other argument with a usage error. Without it cobra prints
// help and exits 0 for "airgapper helm imagess", so a typo in a pipeline
// "succeeds". Called without arguments, a group prints its help and succeeds,
// the same as --help.
func asGroup(cmd *cobra.Command) *cobra.Command {
	cmd.Args = groupArgs
	cmd.RunE = func(c *cobra.Command, _ []string) error { return c.Help() }
	return cmd
}

// groupArgs rejects the arguments left over once cobra has resolved the known
// subcommands. Arguments after "--" are ignored, as cobra itself does for the
// root command, so "go run ./cmd/airgapper -- --help" still prints help.
func groupArgs(cmd *cobra.Command, args []string) error {
	if n := cmd.ArgsLenAtDash(); n >= 0 {
		args = args[:n]
	}
	if len(args) == 0 {
		return nil
	}
	msg := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
	if !cmd.DisableSuggestions {
		if cmd.SuggestionsMinimumDistance <= 0 {
			cmd.SuggestionsMinimumDistance = 2
		}
		if suggestions := cmd.SuggestionsFor(args[0]); len(suggestions) > 0 {
			for i, s := range suggestions {
				suggestions[i] = strconv.Quote(s)
			}
			msg += fmt.Sprintf(" (did you mean %s?)", strings.Join(suggestions, " or "))
		}
	}
	return usage(fmt.Errorf("%s; run '%s --help' for usage", msg, cmd.CommandPath()))
}

// noArgs rejects positional arguments to a command that takes none, so a stray
// or misplaced argument is a usage error rather than silently ignored.
func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return usage(fmt.Errorf("unexpected argument %q for %q, which takes only flags; run '%s --help' for usage",
			args[0], cmd.CommandPath(), cmd.CommandPath()))
	}
	return nil
}

// requireNoArgs sets noArgs on every command below cmd that has no
// subcommands and declares no argument validation of its own.
func requireNoArgs(cmd *cobra.Command) {
	for _, c := range cmd.Commands() {
		switch {
		case c.HasSubCommands():
			requireNoArgs(c)
		case c.Args == nil:
			c.Args = noArgs
		}
	}
}
