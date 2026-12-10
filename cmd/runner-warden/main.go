// Command runner-warden manages ephemeral self-hosted GitHub Actions runners.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/orimovo/runner-warden/internal/config"
	"github.com/orimovo/runner-warden/internal/daemon"
	"github.com/orimovo/runner-warden/internal/hookapi"
)

var (
	version = "dev"
	commit  = ""
	date    = ""
)

var instanceFlag string

func main() {
	daemon.Version = version
	root := &cobra.Command{
		Use:              "runner-warden",
		Short:            "Autoscaling manager for self-hosted GitHub Actions runners",
		SilenceUsage:     true,
		SilenceErrors:    true,
		Args:             cobra.NoArgs,
		PersistentPreRun: func(*cobra.Command, []string) { initUI() },
	}
	root.RunE = func(cmd *cobra.Command, _ []string) error { return runMenu(cmd) }
	root.PersistentFlags().StringVar(&instanceFlag, "instance", "", "instance name (default: the only configured instance)")
	root.PersistentFlags().BoolVar(&plainFlag, "plain", false, "no colour, no redrawn lines, no menus or questions")
	root.PersistentFlags().BoolVar(&noColorFlag, "no-color", false, "no colour (also NO_COLOR=1)")
	root.AddCommand(
		versionCmd(), aboutCmd(), daemonCmd(), hookCmd(), statusCmd(), drainCmd(), killCmd(), cleanupCmd(), depsCmd(), grantAccessCmd(), macCmd(), logsCmd(), doctorCmd(), cloudCmd(),
		proxyCmd(), setupCmd(), migrateCmd(), configCmd(), windowsCmd(), uninstallCmd(), updateCmd(), agentCmd(), hostCmd(), registryCmd(),
	)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := root.ExecuteContext(ctx); err != nil {
		var ec exitCode
		if errors.As(err, &ec) {
			os.Exit(int(ec)) // the command already said why
		}
		fmt.Fprintln(os.Stderr, "runner-warden:", err)
		os.Exit(1)
	}
}

// exitCode lets commands choose a non-1 exit status.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func versionCmd() *cobra.Command {
	var short bool
	c := &cobra.Command{
		Use:   "version",
		Short: "Print the version (the about screen on a terminal)",
		Long: "On a terminal, version shows the about screen. Piped, or with --short, it prints one line: " +
			"runner-warden <version>, with the commit and build date in brackets when known.",
		Run: func(cmd *cobra.Command, _ []string) {
			if !short && ui.TTY && cmd.OutOrStdout() == os.Stdout {
				showAbout()
				return
			}
			fmt.Fprintf(cmd.OutOrStdout(), "runner-warden %s", version)
			if commit != "" {
				fmt.Fprintf(cmd.OutOrStdout(), " (%s, %s)", commit, date)
			}
			fmt.Fprintln(cmd.OutOrStdout())
		},
	}
	c.Flags().BoolVar(&short, "short", false, "print one line, as when piped")
	return c
}

// errNoInstance is what a machine without runner-warden of its own hears. A
// host that another runner-warden drives over SSH (a [[linux.host]]) is the
// usual case, so the message names that before setup.
var errNoInstance = errors.New("runner-warden is not set up on this machine. " +
	"If another runner-warden drives it over SSH (a linked host), run this command there instead; " +
	"otherwise run `sudo runner-warden setup`")

// resolveInstance returns --instance, or the single configured instance.
func resolveInstance() (string, error) {
	if instanceFlag != "" {
		return instanceFlag, nil
	}
	entries, err := filepath.Glob(filepath.Join(config.EtcDir, "*", "config.toml"))
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		// Without root, /etc/runner-warden may not be listable: the control
		// sockets in /run name the running instances too.
		socks, _ := filepath.Glob(filepath.Join(config.RunDir, "*.sock"))
		for _, s := range socks {
			entries = append(entries, filepath.Join(strings.TrimSuffix(s, ".sock"), "config.toml"))
		}
	}
	switch len(entries) {
	case 0:
		return "", errNoInstance
	case 1:
		return filepath.Base(filepath.Dir(entries[0])), nil
	default:
		var names []string
		for _, e := range entries {
			names = append(names, filepath.Base(filepath.Dir(e)))
		}
		return "", fmt.Errorf("several instances configured (%s); pass --instance", strings.Join(names, ", "))
	}
}

func loadConfig() (*config.Config, error) {
	inst, err := resolveInstance()
	if err != nil {
		return nil, err
	}
	return config.Load(config.Path(inst))
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	_ = l.UnmarshalText([]byte(level))
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
}

func controlClient() (*hookapi.Client, error) {
	inst, err := resolveInstance()
	if err != nil {
		return nil, err
	}
	sock := config.SocketPath(inst)
	if err := ensureAccess(sock); err != nil {
		return nil, err
	}
	return hookapi.NewClient(sock), nil
}

func hookCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "hook job-started|job-completed",
		Short:  "Runner job hook (called inside runner containers)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			code := hookapi.RunHook(cmd.Context(), args[0], os.Getenv, os.Stderr, hookapi.HookOptions{
				Log: slog.New(slog.NewTextHandler(os.Stderr, nil)),
			})
			if code != 0 {
				return exitCode(code)
			}
			return nil
		},
	}
}
