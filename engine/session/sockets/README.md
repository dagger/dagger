# Serve a native socket

A native socket has an ID within a session and at most one active listener. A module
can create the socket in one call and serve it in a later call.

```go
sock := dag.NativeSocket()
ln, err := socket.Listen(ctx, sock)
if err != nil {
    return err
}
defer ln.Close()
```

## Create the socket

`nativeSocket { id }` creates a fresh socket. The engine records its owner
in the session. In a module, the owner is the module implementation. Outside
a module, the owner is the Dagger client. Creation needs no listener, SDK
server or extra GraphQL header.

Keep the returned socket ID. A new evaluation of `nativeSocket` creates a
different socket. Use `ln.Socket` in Go or `listener.socket` in Python and TypeScript
to build endpoints from the registered ID. This avoids a second evaluation
of the original query.

## Register a listener

The first listener starts a shared gRPC server in the SDK process. The SDK
opens a connection to the session port with the session token and requests
an HTTP/1.1 upgrade on `GET /socketServer` with `Upgrade: dagger-socket-v1`.
The session replies with status 101 and a random `Dagger-Socket-Server` ID.
The SDK sends one zero byte to confirm that it has read the response.
This keeps HTTP/2 bytes out of the HTTP/1.1 reader. The SDK then serves
gRPC on that connection.

```text
SDK  ── SocketListener.Listen(socket ID, server ID) ──► engine
SDK  ◄──────────────────── Listening ───────────────── engine
               registration stays open
```

The registration uses the regular SDK-to-engine gRPC connection. The
engine resolves the socket in the session and checks the caller's identity.
It rejects a different owner or a second active listener. It confirms the
registration after it installs the route.

## Connect

```text
                         Socket.Connect          Socket.Connect
container -> engine ---------------------> CLI -------------------> SDK
                        session attachables      upgraded connection

inside an exec
                         Socket.Connect
container -> engine ---------------------> SDK
                        upgraded connection
```

The engine puts the socket ID in gRPC metadata (`dagger-socket-id`).
The CLI uses `dagger-socket-server` to select the SDK process. The SDK
uses the socket ID to select the listener. Inside an exec the engine owns
the session port and calls the SDK directly. Existing host services stay
on the session attachables.

The SDK sends `dagger-socket-connected: true` when it accepts the call.
The gRPC client ends its request stream to finish writing. The server
sends `close_write` to finish writing and keep reading. The final gRPC
status ends the call.

## Release the socket

Closing the listener ends the registration stream. The engine releases
the route before it returns the final status. Cancellation or process exit
also ends the registration. The owner can then register the same ID again
in the same session. A live listener requires a running SDK process.
