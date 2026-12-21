package mac

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/propagation"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// NewSessionTokenWriter redacts a session token even when it crosses writes.
// Closing it flushes any remaining text and leaves the destination open.
func NewSessionTokenWriter(dst io.Writer, token string) io.WriteCloser {
	return &sessionTokenWriter{dst: dst, token: []byte(token)}
}

type sessionTokenWriter struct {
	dst            io.Writer
	token, pending []byte
}

func (w *sessionTokenWriter) Write(p []byte) (int, error) {
	if len(w.token) == 0 {
		return w.dst.Write(p)
	}
	w.pending = append(w.pending, p...)
	data := w.pending
	for {
		before, after, found := bytes.Cut(data, w.token)
		if !found {
			break
		}
		if len(before) != 0 {
			if _, err := w.dst.Write(before); err != nil {
				return 0, err
			}
		}
		if _, err := io.WriteString(w.dst, "***"); err != nil {
			return 0, err
		}
		data = after
	}
	keep := min(len(data), len(w.token)-1)
	for keep > 0 && !bytes.HasPrefix(w.token, data[len(data)-keep:]) {
		keep--
	}
	if len(data) > keep {
		if _, err := w.dst.Write(data[:len(data)-keep]); err != nil {
			return 0, err
		}
	}
	w.pending = append(w.pending[:0], data[len(data)-keep:]...)
	return len(p), nil
}

func (w *sessionTokenWriter) Close() error {
	if len(w.pending) == 0 {
		return nil
	}
	_, err := w.dst.Write(w.pending)
	w.pending = nil
	return err
}

func validateNestedSession(token, clientID string, private bool) error {
	if token == "" && clientID == "" {
		return nil
	}
	if !private {
		return status.Error(codes.InvalidArgument, "a nested Dagger session requires a private Mac workspace")
	}
	if token == "" || clientID == "" || len(token) > 256 || len(clientID) > 256 ||
		strings.ContainsAny(token, "\x00\n\r:") || strings.ContainsAny(clientID, "\x00\n\r") {
		return status.Error(codes.InvalidArgument, "invalid nested Dagger session credentials")
	}
	return nil
}

func (g *guest) nestedSessionEnv() string {
	return g.dir + "/nested-session"
}

func (g *guest) stageNestedSession(ctx context.Context, token, clientID string, port uint32, withSecrets bool) error {
	if port == 0 {
		return errors.New("the Mac provider did not open a nested Dagger session listener")
	}
	if err := g.stageNestedCLI(ctx); err != nil {
		return err
	}
	var env strings.Builder
	if withSecrets {
		env.WriteString(". " + quote(g.dir+"/secrets") + " || return 1\n")
	}
	// Join the action's trace without making its trace ID a Buildbarn input.
	traceHeaders := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, traceHeaders)
	for _, key := range []string{"traceparent", "tracestate"} {
		if value := traceHeaders.Get(key); value != "" {
			env.WriteString("export " + strings.ToUpper(key) + "=" + quote(value) + "\n")
		}
	}
	env.WriteString("export DAGGER_SESSION_PORT=" + strconv.FormatUint(uint64(port), 10) + "\n")
	env.WriteString("export DAGGER_SESSION_TOKEN=" + quote(token) + "\n")
	env.WriteString("export _DAGGER_NESTED_CLIENT_ID=" + quote(clientID) + "\n")
	env.WriteString("export PATH=\"${PATH:-/usr/bin:/bin:/usr/sbin:/sbin}\":" + quote(g.dir+"/nested-bin") + "\n")
	env.WriteString("dagger_nested_start() {\n")
	env.WriteString("  dagger_nested_dir=" + quote(g.dir) + "\n")
	env.WriteString(startNestedHelper)
	env.WriteString("}\ndagger_nested_start || return 1\nunset -f dagger_nested_start\n")
	writeFile := "set -eu; umask 077; /bin/cat > " + quote(g.nestedSessionEnv())
	// The SSH input carries the environment values. Neither the SSH arguments
	// nor Buildbarn's command graph includes the session token.
	if _, err := g.runOnLease(ctx, writeFile, strings.NewReader(env.String())); err != nil {
		return errors.New("stage the nested Dagger session environment on the Mac")
	}
	return nil
}

const startNestedHelper = `
  dagger_nested_bin="$dagger_nested_dir/nested-bin/dagger"
  dagger_nested_pidfile="$dagger_nested_dir/nested-helper.pid"
  dagger_nested_ready="$dagger_nested_dir/nested-helper.ready"
  if [ -f "$dagger_nested_pidfile" ]; then
    IFS= read -r dagger_nested_pid < "$dagger_nested_pidfile" || return 1
    if [ "$(/bin/cat "$dagger_nested_ready")" = READY ] && kill -0 "$dagger_nested_pid" 2>/dev/null; then
      return 0
    fi
    printf '%s\n' 'The nested Dagger session helper has stopped.' >&2
    return 1
  fi

  # Keep the lease's one attachables connection across a failed command and
  # its interactive failure shell. The provider stops this process on release.
  /usr/bin/perl -MPOSIX=setsid -e 'defined setsid() or die; exec { $ARGV[0] } @ARGV' -- \
    "$dagger_nested_bin" internal-mac-session </dev/null >"$dagger_nested_ready" 2>/dev/null &
  dagger_nested_pid=$!
  printf '%s\n' "$dagger_nested_pid" > "$dagger_nested_pidfile" || return 1
  dagger_nested_attempt=0
  while kill -0 "$dagger_nested_pid" 2>/dev/null; do
    [ "$(/bin/cat "$dagger_nested_ready")" != READY ] || return 0
    if [ "$dagger_nested_attempt" -ge 200 ]; then
      kill "$dagger_nested_pid" 2>/dev/null || :
      printf '%s\n' 'Timed out waiting for the nested Dagger session helper.' >&2
      return 1
    fi
    dagger_nested_attempt=$((dagger_nested_attempt + 1))
    /bin/sleep 0.1
  done
  dagger_nested_status=0
  wait "$dagger_nested_pid" || dagger_nested_status=$?
  printf 'The nested Dagger session helper exited before registration (status %s).\n' "$dagger_nested_status" >&2
  return 1
`

const stopNestedHelper = `
set -eu
dir=$1
if [ ! -f "$dir/nested-helper.pid" ]; then exit 0; fi
IFS= read -r pid < "$dir/nested-helper.pid"
case "$pid" in ''|*[!0-9]*) exit 1 ;; esac
[ "$pid" -gt 1 ]
is_helper() {
  command=$(/bin/ps -ww -p "$pid" -o command=) || return 1
  [ "$command" = "$dir/nested-bin/dagger internal-mac-session" ]
}
if ! is_helper; then exit 0; fi
kill -TERM "$pid" 2>/dev/null || :
for signal in TERM KILL; do
  for delay in 1 2 3 4 5 6 7 8 9 10; do
    if ! is_helper; then exit 0; fi
    /bin/sleep 0.1
  done
  if [ "$signal" = TERM ] && is_helper; then kill -KILL "$pid" 2>/dev/null || :; fi
done
exit 1
`

func (g *guest) stopNestedSession(parent context.Context, rootAuthorized bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancel()
	args := []string{"/bin/sh", "-c", stopNestedHelper, "mac-nested-session", g.dir}
	if rootAuthorized {
		args = append([]string{"/usr/bin/sudo", "-n", "--"}, args...)
	}
	if _, err := g.runOnLease(ctx, argv(args), nil); err != nil {
		return fmt.Errorf("stop the nested Dagger session helper: %w", err)
	}
	return nil
}
