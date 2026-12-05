package mac

import (
	"context"
	"errors"
	"io"
	"os/exec"
)

func allowsLiveOutput(r *LeaseRequest) bool {
	return r.PrivateMachine && len(r.Secrets) == 0
}

// The pinned Buildbarn worker writes stdout and stderr to regular files in
// its build directory. A private lease has one worker and one execution, so
// each channel has at most one file. Follow the open file even if Buildbarn
// removes its directory while uploading the final action results.
const watchOutputScript = `
use strict;
use warnings;
use IO::Select;

my ($dir, $channel) = @ARGV;
my $control = IO::Select->new(\*STDIN);
my $output;
while (1) {
    if (!$output) {
        for my $file (glob "$dir/build/*/$channel") {
            next unless -f $file && !-l $file;
            last if open $output, '<', $file;
            undef $output;
        }
    }
    my $wait = 0.1;
    if ($output) {
        my $size = sysread($output, my $bytes, 16384);
        die "read Buildbarn output: $!" unless defined $size;
        $wait = 0 if $size != 0;
        while (length $bytes) {
            my $wrote = syswrite(STDOUT, $bytes);
            die "send Buildbarn output: $!" unless defined $wrote;
            substr($bytes, 0, $wrote, '');
        }
    }
    # SSH closes the control input when the client stops following output.
    last if $control->can_read($wait);
}
`

func (g *guest) watchOutput(parent context.Context, channel string, stream Machines_ConnectServer) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	opts, err := g.sshOptions()
	if err != nil {
		return err
	}
	command := argv([]string{"/usr/bin/perl", "-e", watchOutputScript, "--", g.dir, channel})
	cmd := exec.CommandContext(ctx, g.sshProgram(), append(opts, "--", g.endpoint, command)...)
	control, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer control.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer output.Close()
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		_ = control.Close()
		cancel()
		_ = cmd.Wait()
	}()
	var buffer [16 << 10]byte
	for {
		n, err := output.Read(buffer[:])
		if n != 0 {
			// send may return before the stream writer stops using the data.
			frame := &Bytes{Data: append([]byte(nil), buffer[:n]...)}
			if err := send(ctx, func() error { return stream.Send(frame) }); err != nil {
				return err
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
