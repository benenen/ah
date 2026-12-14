package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/benenen/ah/internal/config"
	"github.com/benenen/ah/internal/forward"
	"github.com/benenen/ah/internal/sshclient"
	"github.com/spf13/cobra"
)

func (a *app) forwardCommand() *cobra.Command {
	var daemon, local, dynamic, remote bool
	var worker, alias, group string
	cmd := &cobra.Command{
		Use:     "forward NAME LISTEN_PORT_OR_ADDRESS [TARGET_PORT_OR_ADDRESS] [-L | -D | -R]",
		Short:   "Forward TCP ports or run a SOCKS5 proxy through SSH",
		Aliases: []string{"f"},
		Long: `Forward TCP ports or run a SOCKS5 proxy over SSH.

Local forwarding (-L, default, similar to ssh -L):
  ah forward NAME LOCAL TARGET
  NAME    Saved SSH connection name
  LOCAL   Local listen port or HOST:PORT (e.g. 8080, 0.0.0.0:8080)
  TARGET  Target port or HOST:PORT reached from the SSH server (e.g. 80, db.internal:5432)

Dynamic SOCKS5 proxy (-D, similar to ssh -D):
  ah forward NAME LOCAL -D
  Starts a local unauthenticated SOCKS5 CONNECT proxy whose targets and DNS
  names are resolved by the SSH server.

Remote forwarding (-R, similar to ssh -R):
  ah forward NAME REMOTE LOCAL_TARGET -R
  Asks the SSH server to listen on REMOTE and forward connections to LOCAL_TARGET
  reachable from this machine. Listening on non-loopback addresses on the server
  requires GatewayPorts in sshd_config.

Bare ports default to 127.0.0.1 on both ends. By default, forwards use a 30s
SSH keepalive (overridable per connection or with --keepalive) and keep
listening after individual client/target failures (--continue-on-error=true).`,
		Example: "  ah forward myserver 8080 80 -d\n  ah forward myserver 0.0.0.0:8080 80 -d\n  ah forward myserver 1080 -D -d\n  ah forward myserver 9000 3000 -R -d",
		Args: func(cmd *cobra.Command, args []string) error {
			if dynamic {
				return cobra.ExactArgs(2)(cmd, args)
			}
			return cobra.ExactArgs(3)(cmd, args)
		},
		ValidArgsFunction: a.completeNames,
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			var ready *os.File
			if worker != "" {
				ready = os.NewFile(3, "forward-ready")
				info, statErr := ready.Stat()
				if statErr != nil || info.Mode()&os.ModeNamedPipe == 0 {
					return fmt.Errorf("forward worker requires a startup pipe")
				}
				defer func() { _ = ready.Close() }()
				defer func() {
					if err != nil {
						_ = json.NewEncoder(ready).Encode(startupResult{Error: err.Error()})
					}
				}()
			}
			kind, listen, target := forward.Local, "", ""
			switch {
			case dynamic:
				kind = forward.Dynamic
				listen, err = parseForwardAddress(args[1])
			case remote:
				kind = forward.Remote
				listen, target, err = parseLocalForward(args[1], args[2])
			default:
				listen, target, err = parseLocalForward(args[1], args[2])
			}
			if err != nil {
				return err
			}
			conn, err := a.connection(args[0])
			if err != nil {
				return err
			}
			if alias != "" {
				if err := config.ValidateName(alias); err != nil {
					return fmt.Errorf("invalid --alias: %w", err)
				}
			}
			if group != "" {
				if err := config.ValidateTag(group); err != nil {
					return fmt.Errorf("invalid --group: %w", err)
				}
			}
			var record forward.Record
			if worker == "" {
				record, err = forward.Allocate(kind, args[0], listen, target)
				if err == nil {
					record.Alias = alias
					record.Group = group
				}
			} else {
				record, err = forward.Read(worker)
				if err == nil && (record.Status != "starting" || record.Kind() != kind || record.Name != args[0] || record.Listen != listen || record.Target != target) {
					err = fmt.Errorf("forward worker does not match its starting record")
				}
			}
			if err != nil {
				return err
			}
			var unlock func() error
			if worker == "" {
				lock, lockErr := forward.Lock(cmd.Context(), record.ID)
				if lockErr != nil {
					return lockErr
				}
				unlock = lock.Unlock
				defer func() { err = errors.Join(err, lock.Close()) }()
				// Re-read after acquiring the lifecycle lock.
				record, err = forward.Read(record.ID)
				if err != nil {
					return err
				}
				if err = a.captureForwardOptions(&record); err != nil {
					return err
				}
				if !cmd.Flags().Changed("keepalive") {
					if d, kerr := conn.KeepAliveDuration(); kerr == nil && d > 0 {
						record.KeepAlive = d
					} else {
						record.KeepAlive = 30 * time.Second
					}
				}
				if err = record.Save(); err != nil {
					return err
				}
			}
			handedOff := false
			defer func() {
				if handedOff {
					return
				}
				if current, readErr := forward.Read(record.ID); err != nil && readErr == nil && current.Status == "starting" {
					record.Status, record.Error = "failed", err.Error()
					err = errors.Join(err, record.Save())
				}
			}()
			if daemon && worker == "" {
				if err = a.startForwardDaemon(cmd, record); err != nil {
					return err
				}
				handedOff = true
				_, err = fmt.Fprintln(cmd.OutOrStdout(), record.ID)
				return err
			}
			handedOff = true
			return a.runForward(cmd, record, ready, unlock)
		},
	}
	a.bindForwardRunFlags(cmd)
	cmd.Flags().BoolVarP(&daemon, "daemon", "d", false, "run in the background and print the generated ID")
	cmd.Flags().BoolVarP(&dynamic, "dynamic", "D", false, "run a local SOCKS5 proxy whose connections the SSH server makes")
	cmd.Flags().BoolVarP(&remote, "remote", "R", false, "listen on the SSH server and forward connections to a local target")
	cmd.Flags().BoolVarP(&local, "local", "L", false, "listen locally and forward connections to a target the SSH server dials (default)")
	cmd.MarkFlagsMutuallyExclusive("local", "dynamic", "remote")
	cmd.Flags().StringVar(&alias, "alias", "", "optional alias for this forward")
	cmd.Flags().StringVar(&group, "group", "", "optional group name for this forward")
	cmd.Flags().StringVar(&worker, "forward-worker", "", "internal worker ID")
	_ = cmd.Flags().MarkHidden("forward-worker")
	var jsonOutput, runningOnly bool
	var statusFilter, groupFilter string
	ls := &cobra.Command{
		Use: "ls", Short: "List forwards and their status", Args: cobra.NoArgs,
		Long: "List forwards and their status. Before filtering, remove unaliased records and logs " +
			"after 7 days stopped or failed, or 24 hours since first observed stale.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if runningOnly {
				statusFilter = "running"
			}
			if statusFilter != "" {
				switch statusFilter {
				case "running", "starting", "stopped", "failed", "stale", "corrupt":
				default:
					return fmt.Errorf("invalid forward status %q (expected running, starting, stopped, failed, stale or corrupt)", statusFilter)
				}
			}
			records, err := forward.ListAndPrune(cmd.Context(), time.Now())
			if err != nil {
				return err
			}
			if statusFilter != "" || groupFilter != "" {
				filtered := make([]forward.Record, 0, len(records))
				for _, r := range records {
					if statusFilter != "" && r.Status != statusFilter {
						continue
					}
					if groupFilter != "" && !strings.EqualFold(r.Group, groupFilter) {
						continue
					}
					filtered = append(filtered, r)
				}
				records = filtered
			}
			if jsonOutput {
				return writeForwardJSON(cmd.OutOrStdout(), records)
			}
			out := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			if _, err := fmt.Fprintln(out, "ID\tTYPE\tNAME\tLISTEN\tTARGET\tPID\tSTATUS\tALIAS\tGROUP\tERROR"); err != nil {
				return err
			}
			for _, r := range records {
				kind, target := forwardFlags[r.Kind()], r.Target
				if r.Status == "corrupt" {
					kind = ""
				}
				if r.Kind() == forward.Dynamic {
					target = "(socks5)"
				}
				aliasCol, groupCol := r.Alias, r.Group
				if aliasCol == "" {
					aliasCol = "-"
				}
				if groupCol == "" {
					groupCol = "-"
				}
				if _, err := fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", r.ID, kind, r.Name, r.Listen, target, r.PID, r.Status, aliasCol, groupCol, sanitizeSingleLine(r.Error)); err != nil {
					return err
				}
			}
			return out.Flush()
		},
	}
	ls.Flags().BoolVar(&jsonOutput, "json", false, "print records as JSON")
	ls.Flags().StringVar(&statusFilter, "status", "", "filter by status: running, starting, stopped, failed, stale, corrupt")
	ls.Flags().StringVar(&groupFilter, "group", "", "filter by group name")
	ls.Flags().BoolVar(&runningOnly, "running", false, "show only running forwards (equivalent to --status running)")
	ls.MarkFlagsMutuallyExclusive("status", "running")
	var killGroup string
	killCmd := &cobra.Command{
		Use: "kill ID_OR_ALIAS | --group GROUP", Short: "Stop a forward by ID, alias or group", Args: func(cmd *cobra.Command, args []string) error {
			if killGroup != "" {
				return cobra.NoArgs(cmd, args)
			}
			return cobra.ExactArgs(1)(cmd, args)
		}, ValidArgsFunction: a.completeForwardIDs("running", "starting"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), a.timeout+5*time.Second)
			defer cancel()
			if killGroup != "" {
				return a.stopForwardGroup(ctx, cmd, killGroup)
			}
			id, err := forward.ResolveID(ctx, args[0])
			if err != nil {
				return err
			}
			return a.stopForwardByID(ctx, cmd, id)
		},
	}
	killCmd.Flags().StringVar(&killGroup, "group", "", "stop all running or starting forwards in a group")
	cmd.AddCommand(ls, killCmd)
	cmd.AddCommand(a.forwardBrowserCommand(), a.forwardRemoveCommand(), a.forwardStartCommand(false), a.forwardStartCommand(true), a.forwardLogsCommand(), a.forwardProfileCommand(), a.forwardUpCommand(), a.forwardDownCommand())
	return cmd
}

func (a *app) stopForwardByID(ctx context.Context, cmd *cobra.Command, id string) error {
	// The launcher holds the lock while connecting or prompting for trust.
	// Cancel startup first so it can finish and release that lock.
	stoppedStartup := false
	current, err := forward.Read(id)
	if err != nil {
		return err
	}
	if current.Status == "starting" {
		if err := forward.Stop(ctx, current.ID); err != nil {
			return err
		}
		stoppedStartup = true
	}
	lock, err := forward.Lock(ctx, id)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	current, err = forward.Read(id)
	if err != nil {
		return err
	}
	if !stoppedStartup || (current.Status != "stopped" && current.Status != "failed") {
		if err := forward.Stop(ctx, id); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Stopped %s\n", id)
	return err
}

func (a *app) stopForwardGroup(ctx context.Context, cmd *cobra.Command, group string) error {
	records, err := forward.List(ctx)
	if err != nil {
		return err
	}
	var matched []forward.Record
	for _, r := range records {
		if strings.EqualFold(r.Group, group) && (r.Status == "running" || r.Status == "starting") {
			matched = append(matched, r)
		}
	}
	if len(matched) == 0 {
		return fmt.Errorf("no active forwards in group %q", group)
	}
	var failed []error
	for _, r := range matched {
		if err := a.stopForwardByID(ctx, cmd, r.ID); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", r.ID, err))
		}
	}
	if len(failed) > 0 {
		return errors.Join(failed...)
	}
	return nil
}

func (a *app) bindForwardRunFlags(target *cobra.Command) {
	target.Flags().BoolVar(&a.forwardReconnect, "reconnect", false, "reconnect after a running forward fails, with exponential backoff")
	target.Flags().BoolVar(&a.forwardContinue, "continue-on-error", true, "keep listening after an individual target or relay failure (use --continue-on-error=false to exit on first error)")
}

func sanitizeSingleLine(s string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(s))
}

func (a *app) runForward(cmd *cobra.Command, record forward.Record, ready *os.File, unlock func() error) (err error) {
	var reg *forward.Registration
	defer func() {
		if reg == nil && err != nil {
			record.Status, record.Error = "failed", err.Error()
			err = errors.Join(err, record.Save())
		}
	}()
	connection, err := a.connection(record.Name)
	if err != nil {
		return err
	}
	parentCtx := cmd.Context()
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()
	cmd.SetContext(ctx)
	defer cmd.SetContext(parentCtx)
	reg, err = forward.RegisterStarting(record, cancel)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, reg.Close(err)) }()
	kind := record.Kind()
	var listener net.Listener
	// Bind a local port before connecting so a busy port fails without SSH.
	if kind != forward.Remote {
		listener, err = (&net.ListenConfig{}).Listen(ctx, "tcp", record.Listen)
		if err != nil {
			return fmt.Errorf("listen for forwarding: %w", err)
		}
		defer func() {
			if listener != nil {
				_ = listener.Close()
			}
		}()
	}
	opts := a.connectionSSHOptions(cmd, record.Name, connection, true)
	opts.KeepAlive = record.KeepAlive
	client, err := a.dialSSH(ctx, cmd, record.Name, connection, opts, true)
	if err != nil {
		return err
	}
	defer func() {
		if client != nil {
			_ = client.Close()
		}
	}()
	if kind == forward.Remote {
		listener, err = client.ListenRemote(ctx, record.Listen)
		if err != nil {
			return err
		}
		defer func() {
			if listener != nil {
				_ = listener.Close()
			}
		}()
	}
	record.Listen = listener.Addr().String()
	reg.Record.Listen = record.Listen
	if err = reg.Running(); err != nil {
		return err
	}
	if ready != nil {
		if err = json.NewEncoder(ready).Encode(startupResult{ID: record.ID}); err != nil {
			return err
		}
		if err = ready.Close(); err != nil {
			return err
		}
	} else {
		if _, err = fmt.Fprintln(cmd.OutOrStdout(), record.ID); err != nil {
			return err
		}
		var banner string
		switch kind {
		case forward.Dynamic:
			banner = fmt.Sprintf("SOCKS5 proxy on %s via %s", record.Listen, record.Name)
		case forward.Remote:
			banner = fmt.Sprintf("Forwarding %s on %s -> local %s", record.Listen, record.Name, record.Target)
		default:
			banner = fmt.Sprintf("Forwarding %s -> %s via %s", record.Listen, record.Target, record.Name)
		}
		if _, err = fmt.Fprintf(cmd.ErrOrStderr(), "%s (Ctrl+C to stop)\n", banner); err != nil {
			return err
		}
	}
	if unlock != nil {
		if err = unlock(); err != nil {
			return err
		}
	}
	var reportMu sync.Mutex
	report := func(requestErr error) {
		reportMu.Lock()
		defer reportMu.Unlock()
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s %v\n", time.Now().Format(time.RFC3339), requestErr)
	}
	options := sshclient.ForwardOptions{ContinueOnError: record.ContinueOnError, Report: report}

	for {
		switch kind {
		case forward.Dynamic:
			err = client.ForwardDynamic(ctx, listener, report)
		case forward.Remote:
			err = client.ForwardRemote(ctx, listener, record.Target, options)
		default:
			err = client.ForwardLocal(ctx, listener, record.Target, options)
		}
		if !record.Reconnect || ctx.Err() != nil {
			break
		}
		reg.Record.Error = "reconnecting: " + err.Error()
		if saveErr := reg.Record.Save(); saveErr != nil {
			return errors.Join(err, saveErr)
		}
		report(err)
		err = retryForward(ctx, func() error {
			var attemptErr error
			client, listener, attemptErr = a.reopenForward(cmd, record)
			if attemptErr != nil {
				report(attemptErr)
			}
			return attemptErr
		})
		if err != nil {
			break
		}
		reg.Record.Error = ""
		if err = reg.Record.Save(); err != nil {
			return err
		}
	}

	if errors.Is(err, context.Canceled) && parentCtx.Err() == nil {
		return nil // A control-channel stop is a normal shutdown.
	}
	return err
}

// forwardFlags labels each forward type in `ls` with the flag that creates it.
var forwardFlags = map[string]string{forward.Local: "-L", forward.Dynamic: "-D", forward.Remote: "-R"}

type startupResult struct{ ID, Error string }

func parseLocalForward(local, target string) (string, string, error) {
	local, err := parseForwardAddress(local)
	if err != nil {
		return "", "", err
	}
	target, err = parseForwardAddress(target)
	if err != nil {
		return "", "", err
	}
	return local, target, nil
}

// parseForwardAddress accepts PORT or HOST:PORT; a bare port means 127.0.0.1.
func parseForwardAddress(address string) (string, error) {
	if !strings.Contains(address, ":") {
		address = net.JoinHostPort("127.0.0.1", address)
	}
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return "", fmt.Errorf("invalid forwarding address %q: %w", address, err)
	}
	if host == "" || strings.ContainsAny(host, "[] \t\r\n") {
		return "", fmt.Errorf("forwarding hosts must not be empty or contain whitespace")
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return "", fmt.Errorf("forwarding ports must be between 1 and 65535")
	}
	return address, nil
}

// forwardJSON is the stable shape of `ah forward ls --json`. Internal record
// fields such as the transient control socket stay out of the CLI contract.
type forwardJSON struct {
	ID      string    `json:"id"`
	Alias   string    `json:"alias,omitempty"`
	Group   string    `json:"group,omitempty"`
	Type    string    `json:"type"`
	Name    string    `json:"name"`
	Listen  string    `json:"listen"`
	Target  string    `json:"target"`
	PID     int       `json:"pid"`
	Status  string    `json:"status"`
	Started time.Time `json:"started"`
	Error   string    `json:"error,omitempty"`
}

func writeForwardJSON(w io.Writer, records []forward.Record) error {
	out := make([]forwardJSON, 0, len(records))
	for _, r := range records {
		out = append(out, forwardJSON{
			ID: r.ID, Alias: r.Alias, Group: r.Group, Type: r.Kind(), Name: r.Name, Listen: r.Listen, Target: r.Target,
			PID: r.PID, Status: r.Status, Started: r.Started, Error: r.Error,
		})
	}
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(out)
}
