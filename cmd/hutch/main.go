package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/client"
	"github.com/mouizahmed/hutch/internal/config"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
)

// exitError carries a remote command's exit code back to main.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

func main() {
	root := newRoot()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := root.ExecuteContext(ctx)
	stop()
	var code exitError
	switch {
	case errors.As(err, &code):
		os.Exit(int(code))
	case err != nil:
		fmt.Fprintln(os.Stderr, "hutch:", rpc.Plain(err))
		os.Exit(1)
	}
}

// newRoot is every command.
func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "hutch",
		Short:         "Every coding agent gets its own computer",
		Version:       version.String(),
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.AddGroup(&cobra.Group{ID: "boxes", Title: "Boxes:"}, &cobra.Group{ID: "environments", Title: "Environments and templates:"},
		&cobra.Group{ID: "setup", Title: "Setup:"})
	root.AddCommand(boxCommands()...)
	root.AddCommand(headlessRunCommand())
	root.AddCommand(sessionCommands()...)
	root.AddCommand(threadCommands()...)
	root.AddCommand(gitCommands()...)
	root.AddCommand(handoffCommands()...)
	root.AddCommand(forwardCommands()...)
	root.AddCommand(shareCommand())
	root.AddCommand(statusCommand(), eventsCommand())
	root.AddCommand(setupCommands()...)
	root.AddCommand(moveCommand(), resizeCommand(), boxProfileCommand(), operationsCommand(), doctorCommand())
	root.AddCommand(configCommands(), initCommand(), templateCommands(), environmentCommands(), sizesCommand(), userCommands(), loginCommand(), githubCommand(), authCommands(), modelsCommand(), apiCommands(), notifyCommand(), webhookCommand(), webCommand(), mcpCommand())

	setHelp(root)
	return root
}

// machineTarget uses the explicit environment or saved SSH target, otherwise
// this computer's daemon (empty). The machine key stays local and is never synced.
func machineTarget() string {
	if t := os.Getenv("HUTCH_MACHINE"); t != "" {
		return t
	}
	d, err := config.ReadFile(config.User, config.UserPath())
	if err != nil {
		return ""
	}
	return config.New(d).String("machine")
}

func dial() (*yamux.Session, error) {
	return dialTarget(machineTarget())
}

func dialTarget(target string) (*yamux.Session, error) {
	return dialTargetWith(target, false)
}

// errNoMachine is returned when neither a remote machine nor a local hutchd
// socket is present yet (first-run state).
var errNoMachine = errors.New("no machine set")

func dialTargetWith(target string, fresh bool) (*yamux.Session, error) {
	var (
		sess *yamux.Session
		err  error
	)
	if fresh {
		sess, err = client.DialFresh(target, client.Socket)
	} else {
		sess, err = client.Dial(target, client.Socket)
	}
	if err != nil {
		if target == "" {
			switch {
			case errors.Is(err, os.ErrNotExist):
				return nil, fmt.Errorf("%w: run `hutch setup <ssh-host>` to set up a server, or `hutch config set machine <ssh-host>` to connect to an existing one", errNoMachine)
			case errors.Is(err, os.ErrPermission):
				return nil, fmt.Errorf("cannot access local hutchd (%s: permission denied); log out and back in if you were just added to the hutch group", client.Socket)
			default:
				return nil, fmt.Errorf("%w (hutch setup <ssh-host>, or machine in %s) and no hutchd on this computer: %w", errNoMachine, config.UserPath(), err)
			}
		}
		return nil, fmt.Errorf("connect to %s: %w", target, err)
	}
	return sess, nil
}

// checkVersion refuses a machine whose hutchd is older than this CLI speaks;
// hutchd refuses a CLI that is too old for it. When target is non-empty (an SSH
// connection), the lead records it as its own SSH target if it has none yet.
func checkVersion(ctx context.Context, sess *yamux.Session, target string) error {
	var h api.Handshake
	err := rpc.Call(ctx, sess, api.Hello, api.Handshake{Protocol: api.Protocol, Version: version.String(), SSH: target}, &h)
	switch {
	case err != nil && strings.Contains(err.Error(), "unknown method"):
		return fmt.Errorf("the machine's hutchd is older than hutch %s on this computer: hutch machine upgrade", version.String())
	case err != nil:
		if msg := client.SSHError(); msg != "" && strings.Contains(err.Error(), "EOF") {
			return fmt.Errorf("%s: %s", machineTarget(), msg)
		}
		return err
	case h.Protocol < api.Protocol:
		return fmt.Errorf("the machine's hutchd %s is older than hutch %s on this computer: hutch machine upgrade", h.Version, version.String())
	}
	if h.LeadDown != "" {
		leadDown = true
		fmt.Fprintln(os.Stderr, "warning:", h.LeadDown)
	}
	return nil
}

// leadDown is set when the machine is a worker whose lead is unreachable, which
// serves only its own boxes.
var leadDown bool

// connect opens a session to the machine and syncs the user config with it.
func connect() (*yamux.Session, error) {
	return connectContext(context.Background())
}

// connectContext is connect with a parent context so Ctrl-C aborts handshakes and config syncs.
func connectContext(ctx context.Context) (*yamux.Session, error) {
	return connectTargetContext(ctx, machineTarget())
}

// Setup and restore must keep using their explicit host, even when a daemon
// already runs locally or this process predates its hutch group membership.
func connectTarget(target string) (*yamux.Session, error) {
	return connectTargetWith(context.Background(), target, false)
}

// connectTargetFresh is like connectTarget, but dials without SSH ControlMaster
// reuse so newly added hutch group membership takes effect immediately.
func connectTargetFresh(target string) (*yamux.Session, error) {
	return connectTargetWith(context.Background(), target, true)
}

func connectTargetContext(ctx context.Context, target string) (*yamux.Session, error) {
	return connectTargetWith(ctx, target, false)
}

func connectTargetWith(ctx context.Context, target string, fresh bool) (*yamux.Session, error) {
	if _, err := config.ReadFile(config.User, config.UserPath()); err != nil {
		return nil, fmt.Errorf("%w\n  fix it with: hutch config edit", err)
	}
	sess, err := dialTargetWith(target, fresh)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, checkInTimeout)
	defer cancel()
	if err := checkVersion(ctx, sess, target); err != nil {
		sess.Close()
		return nil, checkInError(ctx, target, err)
	}
	if leadDown {
		return sess, nil
	}
	if err := syncUserConfig(ctx, sess, target, ""); err != nil {
		sess.Close()
		if msg := client.SSHError(); msg != "" && strings.Contains(err.Error(), "EOF") {
			return nil, fmt.Errorf("%s: %s", target, msg)
		}
		return nil, checkInError(ctx, target, err)
	}
	return sess, nil
}

// checkInTimeout is how long a machine has to answer what every command asks
// before it does anything else.
const checkInTimeout = 30 * time.Second

// checkInError is err, saying which machine and what to try when it's that the
// machine didn't answer in time.
func checkInError(ctx context.Context, target string, err error) error {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return err
	}
	name, where := target, "on "+target
	if target == "" {
		name, where = "this computer's hutchd", "here"
	}
	return fmt.Errorf("%s took more than %d seconds to answer: it may be busy, or its disk slow; try again, and if it goes on, look at journalctl -u hutchd %s", name, int(checkInTimeout.Seconds()), where)
}

// selfPath is this binary as run, not resolved: package managers link it to
// versioned paths.
func selfPath() (string, error) {
	exe, err := exec.LookPath(os.Args[0])
	if err != nil {
		return "", err
	}
	return filepath.Abs(exe)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
