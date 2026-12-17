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

## Serve credentials

Pass a socket to one of two constructors. The resulting object lets a
caller use the provider for that operation. Its GraphQL fields never
return credentials.

| Constructor | Where to pass the provider | RPC |
| --- | --- | --- |
| `gitHttpAuthProvider(socket)` | `git(httpAuthProvider: …)` | [GitHTTPAuth.GetGitCredential](../../../sdk/go/engineconn/streams/git_auth.proto) |
| `containerRegistryAuthProvider(socket)` | `Container.from` or `Container.publish` with `registryAuthProvider` | [ContainerRegistryAuth.GetRegistryCredential](../../../sdk/go/engineconn/streams/registry_auth.proto) |

The engine calls the RPC directly on the SDK's reverse connection. The
`dagger-object-id` header identifies the listener. A listener serves one
protocol. A standalone server can also implement the RPC on a TCP or Unix
socket. In that case the engine opens a gRPC connection to that socket.

**Check the destination in your callback.** Anyone with the provider can
ask Dagger to use it for a different repository. Only return a credential
for an approved destination and operation. Use a trusted connection to a
standalone provider. The socket carries the credential in cleartext.

### Go

Use `dagger.io/dagger/core/githttpauth` for Git and
`dagger.io/dagger/core/registryauth` for registries. A Git callback receives
the remote URL without a fragment. It can return a token as the password.
Git asks for credentials on an HTTP authentication challenge. Each private
submodule or redirected fetch URL gets its own lookup. Git pushes use the
destination's provider and do not follow redirects. A registry mirror gets
a separate lookup for its own host.

```go
listener, err := dag.SocketListener(ctx)
if err != nil {
    return err
}
srv, err := githttpauth.Serve(ctx, listener, func(ctx context.Context, url string) (string, string, error) {
    if url != "https://github.com/example/private.git" {
        return "", "", errors.New("unknown remote")
    }
    token, err := app.InstallationToken(ctx)
    return "x-access-token", token, err
})
if err != nil {
    return err
}
defer srv.Close()

provider := dag.GitHTTPAuthProvider(listener.Socket())
repo := dag.Git("https://github.com/example/private.git", core.GitOpts{HTTPAuthProvider: provider})
sha, err := repo.Branch("main").CommitSHA(ctx)
```

### Python

The registry callback receives the host, repository path and a boolean.
The boolean is true for a push. Both Python helpers take an async function
that returns a username and password. Use `git_http_auth.serve` for Git.

```python
from dagger import dag, registry_auth

async def lookup(host: str, repository: str, push: bool) -> tuple[str, str]:
    if (host, repository, push) != ("registry.example.com", "org/base", False):
        raise PermissionError
    return await credentials.for_pull(host, repository)

listener = await dag.socket_listener()
async with registry_auth.serve(listener, lookup):
    auth = dag.container_registry_auth_provider(listener.socket())
    image = dag.container().from_("registry.example.com/org/base:v1", registry_auth_provider=auth)
    await image.file("/etc/os-release").contents()
```

### TypeScript

Use `gitHTTPAuth.serve` or `registryAuth.serve`. Return a promise for an
object with `username` and `password`. Throw an error to reject a request.

```ts
const listener = await dag.socketListener()
const server = await registryAuth.serve(listener, async (host, repository, push) => {
  if (host !== "registry.example.com" || repository !== "org/app" || !push) {
    throw new Error("unexpected destination")
  }
  return credentials.forPush(host, repository)
})
try {
  const registryAuthProvider = dag.containerRegistryAuthProvider(listener.socket())
  await image.publish("registry.example.com/org/app:v1", { registryAuthProvider })
} finally {
  await server.close()
}
```

Keep the registration open until the operation finishes. A pull into an
empty container completes before the engine shares the image by digest.
A registry can serve public content
without a challenge. Cached results can also avoid a lookup. An explicit
lookup failure stops the operation. Omitting a provider keeps the usual
credential lookup behavior.
