# Serve a socket

Keep the `SocketListener` to serve connections. Give its `Socket` to clients
that need to connect. A client cannot get a listener from a socket.

```go
listener, err := dag.SocketListener(ctx)
if err != nil {
    return err
}
ln, err := socket.Listen(ctx, listener)
if err != nil {
    return err
}
defer ln.Close()
sock := listener.Socket()
```

## Create a listener

Each call to `Query.socketListener` creates a listener in the current
session and returns its ID. It opens no connections. The engine records the
module implementation as the owner. Outside a module, the Dagger client
owns the listener.

The SDK uses `@expectedType(name: "SocketListener")` to return a typed
listener immediately. Registration and `listener.socket` use the same
listener ID in either order. The socket has its own ID. A module can save
its listener in a constructor and serve it in a later method.

```text
Query.socketListener ──► SocketListener ──► SocketListener.Listen
                               │
                             socket
                               ▼
                            Socket ───────► Socket.Connect
```

## Register a listener

The first listener starts a shared gRPC server in the SDK process. The SDK
opens a connection to the session port with the session token and requests
an HTTP/1.1 upgrade on `GET /socketServer` with `Upgrade: dagger-socket-v1`.
The session replies with status 101 and a random `Dagger-Socket-Server` ID.
The SDK sends one zero byte to confirm that it has read the response.
This keeps HTTP/2 bytes out of the HTTP/1.1 reader. The SDK then serves
gRPC on that connection.

```text
SDK  ── SocketListener.Listen(listener ID, server ID) ──► engine
SDK  ◄──────────────────── Listening ───────────────── engine
               registration stays open
```

The registration uses the regular SDK-to-engine gRPC connection. The
engine checks the ID type, session and owner. It rejects a socket ID or
a second active registration. It confirms the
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

A client dials with the socket ID in `dagger-object-id`. For the reverse
call, the engine looks up the active registration. The CLI selects the SDK
process by `dagger-socket-server`. The SDK selects the listener by
`dagger-object-id`. Inside an exec the engine owns
the session port and calls the SDK directly. Existing host services stay
on the session attachables.

The SDK sends `dagger-socket-connected: true` when it accepts the call.
The gRPC client ends its request stream to finish writing. The server
sends `close_write` to finish writing and keep reading. The final gRPC
status ends the call.

## Stop serving

Closing the local server ends the registration stream. The engine releases
the route before it returns the final status. Cancellation or process exit
also ends the registration. The owner can then register the same ID again
in the same session. A live listener requires a running SDK process.

## Serve from a module

A module function can return a server object and exit. The engine adds
`asSocket` to a module object that implements the `SocketServer` method
`serve(listener: SocketListener!): Void`. This also works on a secondary
object such as `WebServer`.

```go
func (m *Example) Web() *WebServer {
    return &WebServer{Message: "hello"}
}

type WebServer struct {
    Message string
}

func (s *WebServer) Serve(ctx context.Context, listener *core.SocketListener) error {
    ln, err := socket.Listen(ctx, listener)
    if err != nil {
        return err
    }
    defer ln.Close()
    return http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        io.WriteString(w, s.Message)
    }))
}
```

A caller with a generated module client can use the socket in a service.

```go
sock := dag.Example().Web().AsSocket()
svc := dag.Service().WithEndpoint("web", sock.AsServiceEndpoint().WithTCPPort(80))
```

`asSocket` saves the object. A service start or a direct connection starts
a separate call to `Serve` with a fresh listener. The engine waits for
registration. All connections to the running server share this call.
The service manager cancels it when the last user releases the server.
