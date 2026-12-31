# `@dagger.io/core`

The generated Dagger API bindings, `core` (also exported as `dag`, its earlier
name), and the typed `connect`.

`client.gen.ts` is **generated** — 23k lines of it — by
`typescript-client:engine:core-bindings`, which renders this engine's schema through
dagger/typescript-sdk's codegen. Do not edit it; `engine:core-bindings/stale` fails
until it matches what that renders.

Everything else here is ordinary source belonging to this repo.

Its **version is the engine release**, not typescript-sdk's, which is why it is
published from here. `@dagger.io/session` is versioned independently, so
`package.json` depends on it by range rather than pinning it: a session release
should not need a core release to go with it.

## Connect to a socket

Use `socket.dial` to open a Node.js `Duplex` stream. Call `end()` to finish
writing. You can still read the response.

```ts
import { connect, socket } from "@dagger.io/core"
import { text } from "node:stream/consumers"

await connect(async (dag) => {
  const target = dag.container().from("alpine")
    .asStdioServer({ args: ["tr", "a-z", "A-Z"] })
    .socket()
  const stream = await socket.dial(target)
  stream.end("hello")
  console.log(await text(stream)) // HELLO
})
```

To let local clients connect, use `const server = await socket.forward(target)`.
By default, Node.js selects a free port on `127.0.0.1`. Use `server.address()`
to get the address and `server.close()` to stop forwarding. The session closes
all active connections when the callback ends.

## Serve a socket

`socket.listen` gives each connection to your handler as a Node.js
`Duplex` stream. Pass the socket to a container without opening a host port.

```ts
import { connect, socket } from "@dagger.io/core"

await connect(async (dag) => {
  const listener = await dag.socketListener()
  const server = await socket.listen(listener, (stream) => {
    stream.pipe(stream)
  })
  try {
    const app = dag.service().withEndpoint(
      "echo", listener.socket().asServiceEndpoint().withTcpPort(8000),
    )
    const result = await dag.container().from("alpine")
      .withServiceBinding("app", app)
      .withExec(["sh", "-c", "echo hello | nc -w 2 app 8000"])
      .stdout()
    console.log(result)
  } finally {
    await server.close()
  }
})
```
