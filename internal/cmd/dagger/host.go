package daggercmd

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"dagger.io/dagger"
	"github.com/spf13/cobra"

	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client"
	"github.com/dagger/dagger/engine/session/hostkey"
	"github.com/dagger/dagger/engine/session/hostshare"
)

// Prototype of host sharing: see hack/designs/host-share.md.

// hostFlag is --host: the ID of the shared host that the command runs on.
var hostFlag string

// selectedHost returns the ID of the shared host that the command runs on,
// or "" when the command runs on its own host.
func selectedHost() (string, error) {
	id := strings.TrimSpace(hostFlag)
	if id != "" && !hostkey.IsID(id) {
		return "", fmt.Errorf("--host: %q is not the ID of a shared host (see 'dagger host share')", id)
	}
	return id, nil
}

// applyHostClientParams makes the session run on the selected host.
func applyHostClientParams(params *client.Params) error {
	id, err := selectedHost()
	if err != nil {
		return err
	}
	params.SharedHost = id
	if id != "" {
		// The holder of the shared host sees the command of each guest.
		params.Command = "dagger " + strings.Join(os.Args[1:], " ")
	}
	return nil
}

var hostCmd = &cobra.Command{
	Use:   "host",
	Short: "Give other clients of the engine access to this host",
	Long: `Give other clients of the same engine access to this host.

'dagger host share' lends this host (its files, secrets, credentials,
network and user config file) and prints its host ID. A command that
runs with --host ID runs on that host.

The host ID does not change. It is the hash of a host key in the user's state
directory. The engine asks each client to prove its host ID with the key.`,
	Args: cobra.NoArgs,
}

var (
	hostShareOnly []string
	hostShareYes  bool
)

var hostShareCmd = &cobra.Command{
	Use:   "share",
	Short: "Give other clients of the engine access to this host",
	Long: `Give other clients of the same engine access to this host.

The command prints the host ID. A command that runs with --host ID is a guest: it uses this host for its files, secrets, credentials, sockets, network
tunnels, and it uses the user config file of this host. A guest
keeps its own terminal.

With --only, the share lends only the given parts of this host. A guest uses
its own host for the other parts.

The command asks you before a new guest host uses this host. With --yes, it
approves every guest host. The command then prints one line for each session
of a guest, and one line for each thing that a guest host uses: the time, the
guest host, the part of this host, and the detail.

A guest command does not need its own client to continue. When its client
disconnects, its session continues, and 'dagger host attach' shows it
again.

The share lasts until this command stops (Ctrl-C).`,
	Example: `  dagger host share
  dagger host share --only op,docker --yes`,
	Args: cobra.NoArgs,
	Annotations: map[string]string{
		// The share is long-lived, and what it prints must stay on the screen.
		progressDefaultKey: "plain",
	},
	RunE: func(cmd *cobra.Command, _ []string) error {
		if !hostShareYes && !stdinIsTTY {
			return errors.New("this command asks you to approve each guest host, and it has no terminal. To approve every guest host, use --yes")
		}
		id, err := selectedHost()
		if err != nil {
			return err
		}
		if id != "" {
			return fmt.Errorf("this command runs on shared host %s: it cannot share it again", id)
		}

		// The command's own output streams reach the screen when the command
		// ends. This command does not end, so it writes to the terminal
		// directly, as `dagger api session` does. The plain progress default
		// keeps the two from mixing.
		share := &holderConsole{
			out:        os.Stdout,
			in:         bufio.NewReader(os.Stdin),
			approveAll: hostShareYes,
			hosts:      map[string]*guestHost{},
		}
		params := client.Params{
			SkipWorkspaceModules: true,
			OnGuestCall:          share.onGuestCall,
			OnGuestSession:       share.onGuestSession,
		}
		return withEngine(cmd.Context(), params, func(ctx context.Context, engineClient *client.Client) error {
			// Without --only the variable is null, and the share lends
			// every part.
			var only any
			if cmd.Flags().Changed("only") {
				only = hostShareOnly
			}
			var res struct{ ShareHost string }
			// The progress of this request is noise in the activity log.
			if err := engineClient.Dagger().Do(engine.ContextWithTelemetrySuppression(ctx), &dagger.Request{
				Query:     `query($only: [String!]) { shareHost(only: $only) }`,
				Variables: map[string]any{"only": only},
			}, &dagger.Response{Data: &res}); err != nil {
				return err
			}

			out := share.out
			lent := engine.HostParts
			if only != nil {
				lent = hostShareOnly
			}
			fmt.Fprintf(out, "Remote access to this host is ON, as host %s.\n", res.ShareHost)
			fmt.Fprintf(out, "A client of this engine with the ID can use: %s, and your user config file.\n", strings.Join(lent, ", "))
			if only != nil {
				fmt.Fprintln(out, "It uses its own host for the rest.")
			}
			if hostShareYes {
				fmt.Fprintln(out, "Every client host with the ID has access (--yes).")
			} else {
				fmt.Fprintln(out, "The command asks you before a new client host has access.")
			}
			fmt.Fprintf(out, "\n  Run a command on it:  dagger --host %s <command>\n\n", res.ShareHost)
			fmt.Fprintln(out, "Press Ctrl-C to stop the access.")
			fmt.Fprintln(out)

			return waitSessionLost(ctx, engineClient)
		})
	},
}

const (
	// hostPollInterval is how often a command checks that its engine
	// session is live.
	hostPollInterval = time.Second
	// hostEventBuffer is the number of guest session events that can wait
	// for 'dagger host attach'.
	hostEventBuffer = 64
	// hostHistoryWait is the time that 'dagger host attach' gives the
	// history of a session to arrive.
	hostHistoryWait = 2 * time.Second
)

// holderConsole is the holder's side of a share. It approves each guest host
// one time, and it prints what the guest hosts use. Every line has the same
// columns: time, guest host, part of the holder's host, detail.
type holderConsole struct {
	in         *bufio.Reader
	approveAll bool

	// mu serializes the approvals.
	mu    sync.Mutex
	hosts map[string]*guestHost // by host ID

	outMu  sync.Mutex
	out    io.Writer
	asking bool
	// held are the lines that arrive while a question waits for its answer.
	held []string
}

// guestHost is what the holder decided and printed about a guest host.
type guestHost struct {
	allowed bool
	// used holds what the host used, so that each thing prints one time.
	used map[string]bool
}

func (s *holderConsole) log(host, part, detail string) {
	line := fmt.Sprintf("%s  %-12s  %-7s  %s\n", time.Now().Format(time.TimeOnly), host, part, detail)
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if s.asking {
		s.held = append(s.held, line)
		return
	}
	io.WriteString(s.out, line)
}

// onGuestCall approves and records one call that the engine makes on this
// host for a guest. It is client.Params.OnGuestCall.
func (s *holderConsole) onGuestCall(_ context.Context, call engine.GuestCall) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	hostID := cmp.Or(call.HostID, call.Host)
	host := s.hosts[hostID]
	if host == nil {
		host = &guestHost{allowed: s.approveAll || s.ask(call), used: map[string]bool{}}
		s.hosts[hostID] = host
		decision := "refused"
		if host.allowed {
			decision = "approved"
		}
		s.log(call.Host, "access", decision)
	}
	if !host.allowed {
		return fmt.Errorf("the holder of the shared host did not approve host %q", call.Host)
	}
	if use := call.Part + " " + call.Detail; call.Detail != "" && !host.used[use] {
		host.used[use] = true
		s.log(call.Host, call.Part, call.Detail)
	}
	return nil
}

// ask asks the person at the holder's terminal to approve a guest host. The
// calls of all guests wait for the answer. The other lines wait too, so that
// they do not break the question.
func (s *holderConsole) ask(call engine.GuestCall) bool {
	s.outMu.Lock()
	s.asking = true
	fmt.Fprintf(s.out, "\nHost %q asks for access to this host. Its command: %s\nAllow host %q? [y/N] ", call.Host, call.Command, call.Host)
	s.outMu.Unlock()

	answer, _ := s.in.ReadString('\n')

	s.outMu.Lock()
	s.asking = false
	for _, line := range s.held {
		io.WriteString(s.out, line)
	}
	s.held = nil
	s.outMu.Unlock()
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}

// onGuestSession prints the start, the detach and the end of a guest
// session. It is client.Params.OnGuestSession.
func (s *holderConsole) onGuestSession(_ context.Context, ev *hostshare.GuestSessionEvent) {
	id := shortID(ev.SessionId)
	switch ev.Kind {
	case hostshare.START:
		s.log(ev.Host, "session", id+" start: "+ev.Command)
	case hostshare.DETACH:
		s.log(ev.Host, "session", id+" detached: its client disconnected")
	case hostshare.END:
		s.log(ev.Host, "session", id+" end")
	}
}

// waitSessionLost waits until ctx is done. It fails when the engine closes
// the session: the share is then lost.
func waitSessionLost(ctx context.Context, engineClient *client.Client) error {
	ticker := time.NewTicker(hostPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if err := engineClient.SessionLost(); err != nil {
			return fmt.Errorf("the share is lost: %w", err)
		}
	}
}

// guestSessionInfo mirrors the GuestSession API type.
type guestSessionInfo struct {
	SessionID string
	ClientID  string
	Command   string
	Hostname  string
	StartedAt time.Time
	Attached  bool
	Running   bool
}

func (s guestSessionInfo) state() string {
	switch {
	case s.Attached && s.Running:
		return "running"
	case s.Attached:
		return "idle"
	case s.Running:
		return "running, detached"
	default:
		return "done, detached"
	}
}

func queryGuestSessions(ctx context.Context, dag *dagger.Client) ([]guestSessionInfo, error) {
	var res struct{ GuestSessions []guestSessionInfo }
	// This is a poll: its own telemetry is noise.
	err := dag.Do(engine.ContextWithTelemetrySuppression(ctx), &dagger.Request{
		Query: `query { guestSessions { sessionId clientId command hostname startedAt attached running } }`,
	}, &dagger.Response{Data: &res})
	return res.GuestSessions, err
}

func shortID(id string) string {
	return id[:min(len(id), 8)]
}

var hostAttachList bool

var hostAttachCmd = &cobra.Command{
	Use:   "attach [SESSION]",
	Short: "Show the progress of a detached session on a shared host",
	Long: `Show the progress of a session that this host started on the shared
host of --host.

A session on a shared host continues when its client disconnects: it is
then detached. The engine knows which host started each session, so this
command lists the sessions of this host (--list) and shows the progress of
one, from its start.

SESSION is a session ID, or the start of one. It is optional when there is
only one session.`,
	Args: cobra.MaximumNArgs(1),
	Annotations: map[string]string{
		showFinalProgressKey: "true",
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := selectedHost()
		if err != nil {
			return err
		}
		if id == "" {
			return errors.New("select a shared host: dagger --host ID host attach")
		}
		params := client.Params{SkipWorkspaceModules: true}
		// The engine sends this client the events of the other sessions of
		// this host. The command reads them after it picks a session.
		events := make(chan *hostshare.GuestSessionEvent, hostEventBuffer)
		if !hostAttachList {
			params.OnGuestSession = func(ctx context.Context, ev *hostshare.GuestSessionEvent) {
				select {
				case events <- ev:
				case <-ctx.Done():
				}
			}
		}
		return withEngine(cmd.Context(), params, func(ctx context.Context, engineClient *client.Client) error {
			sessions, err := queryGuestSessions(ctx, engineClient.Dagger())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if hostAttachList {
				return printGuestSessions(out, sessions)
			}
			target, err := pickGuestSession(sessions, args)
			if err != nil {
				return err
			}
			return showGuestSession(ctx, engineClient, target, events, out)
		})
	},
}

func printGuestSessions(out io.Writer, sessions []guestSessionInfo) error {
	if len(sessions) == 0 {
		fmt.Fprintln(out, "This host has no other sessions on the shared host.")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "SESSION\tSTATE\tSTARTED\tCOMMAND")
	for _, s := range sessions {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", shortID(s.SessionID), s.state(), relativeTime(s.StartedAt), s.Command)
	}
	return w.Flush()
}

func pickGuestSession(sessions []guestSessionInfo, args []string) (guestSessionInfo, error) {
	if len(args) == 0 {
		switch len(sessions) {
		case 0:
			return guestSessionInfo{}, errors.New("this host has no other sessions on the shared host")
		case 1:
			return sessions[0], nil
		default:
			return guestSessionInfo{}, errors.New("there is more than one session: give a SESSION (see dagger --host ID host attach --list)")
		}
	}
	var matches []guestSessionInfo
	for _, s := range sessions {
		if strings.HasPrefix(s.SessionID, args[0]) {
			matches = append(matches, s)
		}
	}
	switch len(matches) {
	case 0:
		return guestSessionInfo{}, fmt.Errorf("no session starts with %q (see dagger --host ID host attach --list)", args[0])
	case 1:
		return matches[0], nil
	default:
		return guestSessionInfo{}, fmt.Errorf("%d sessions start with %q: give more of the ID", len(matches), args[0])
	}
}

// showGuestSession shows the telemetry of another session, from its start,
// until that session has no more work or ends.
func showGuestSession(ctx context.Context, engineClient *client.Client, target guestSessionInfo, events <-chan *hostshare.GuestSessionEvent, out io.Writer) error {
	// The session's spans belong to another command's trace, not to this
	// command's span.
	Frontend.RevealAllSpans()
	stop, err := engineClient.ObserveClient(ctx, target.SessionID, target.ClientID)
	if err != nil {
		return err
	}
	defer stop()

	idle := func() error {
		// The history of the session arrives first. Let it, and the last
		// telemetry, arrive before the command ends.
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(hostHistoryWait):
		}
		quietCtx, cancel := context.WithTimeout(ctx, engineTelemetrySettleTimeout)
		engineClient.WaitTelemetryIdle(quietCtx, engineTelemetryQuiet)
		cancel()
		fmt.Fprintf(out, "Session %s has no work in progress: %s\n", shortID(target.SessionID), target.Command)
		return nil
	}
	if !target.Running {
		return idle()
	}

	ticker := time.NewTicker(hostPollInterval)
	defer ticker.Stop()
	for {
		var ev *hostshare.GuestSessionEvent
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := engineClient.SessionLost(); err != nil {
				return err
			}
			continue
		case ev = <-events:
		}
		if ev.SessionId != target.SessionID {
			continue
		}
		switch ev.Kind {
		case hostshare.END:
			fmt.Fprintf(out, "Session %s ended.\n", shortID(target.SessionID))
			return nil
		case hostshare.IDLE:
			// The event can be older than new work: read the state.
			sessions, err := queryGuestSessions(ctx, engineClient.Dagger())
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			i := slices.IndexFunc(sessions, func(s guestSessionInfo) bool { return s.SessionID == target.SessionID })
			if i < 0 {
				fmt.Fprintf(out, "Session %s ended.\n", shortID(target.SessionID))
				return nil
			}
			if !sessions[i].Running {
				return idle()
			}
		}
	}
}

func init() {
	hostShareCmd.Flags().StringSliceVar(&hostShareOnly, "only", nil,
		"Lend only these parts of the host: "+strings.Join(engine.HostParts, ", ")+", or a secret provider (op, vault)")
	hostShareCmd.Flags().BoolVar(&hostShareYes, "yes", false, "Approve every guest host without a question")
	hostAttachCmd.Flags().BoolVarP(&hostAttachList, "list", "l", false, "List the sessions that this host started on the shared host")

	setCommandCapabilities(hostShareCmd, mayCallEngine, mayRenderPipeline)
	setCommandCapabilities(hostAttachCmd, mayCallEngine, mayRenderPipeline)

	hostCmd.AddCommand(
		hostShareCmd,
		hostAttachCmd,
	)
}
