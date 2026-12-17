package sshforward

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Dial waits for the host to connect before returning the stream.
// Older clients only implement ForwardAgent. They report connection
// errors on the stream and may wait for our first write before sending data.
func Dial(ctx context.Context, client SSHClient) (SSH_ForwardAgentClient, error) {
	stream, err := client.Dial(ctx)
	if err != nil {
		return nil, err
	}
	ack, err := stream.Recv()
	if status.Code(err) == codes.Unimplemented {
		return client.ForwardAgent(ctx)
	}
	if err != nil {
		return nil, err
	}
	if len(ack.Data) != 0 || ack.Eof {
		return nil, errors.New("invalid host socket dial acknowledgement")
	}
	return stream, nil
}
