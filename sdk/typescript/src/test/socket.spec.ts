import * as grpc from "@grpc/grpc-js"
import { loadFileDescriptorSetFromBuffer } from "@grpc/proto-loader"
import { GraphQLClient } from "graphql-request"
import { after, before, describe, it } from "mocha"
import assert from "node:assert/strict"
import { once } from "node:events"
import { type AddressInfo, connect } from "node:net"
import { text } from "node:stream/consumers"
import { setTimeout as delay } from "node:timers/promises"

import { credentialHandler, type Handler } from "../../packages/core/reverse.js"
import { descriptor } from "../../packages/core/stream.gen.js"
import { closeStreams } from "../../packages/core/streams.js"
import { Client, dag, Socket, type ID } from "../api/client.gen.js"
import { Context } from "../common/context.js"
import { createGQLClient } from "../common/graphql/client.js"
import { Connection } from "../common/graphql/connection.js"
import { isBun } from "../common/utils.js"
import { connection } from "../connect.js"
import { socket } from "../socket.js"

interface Message {
  data?: Buffer
  close_write?: boolean
}

describe("Socket transport", function () {
  it("routes credentials by listener and service, and hides upstream errors", async () => {
    const handlers = new Map<string, Handler>([
      [
        "app",
        {
          kind: "git",
          lookup: async (url) => {
            if (url !== "https://example.com/repo") throw new Error("sensitive")
            return { username: "app", password: "token" }
          },
        },
      ],
      [
        "image",
        {
          kind: "registry",
          lookup: async (host, repository, push) => ({
            username: host,
            password: repository + (push ? ":push" : ":pull"),
          }),
        },
      ],
    ])
    const metadata = new grpc.Metadata()
    metadata.set("dagger-object-id", "app")
    const request = {
      url: "https://example.com/repo",
      host: "example.com",
      repository: "org/image",
      push: true,
    }
    const git = credentialHandler(handlers, "git")
    const registry = credentialHandler(handlers, "registry")
    let result: unknown
    const reply: grpc.sendUnaryData<unknown> = (err, cred) => {
      result = err ?? cred
    }
    await git({ metadata, request }, reply)
    assert.deepEqual(result, { username: "app", password: "token" })
    request.url = "https://other.example"
    await git({ metadata, request }, reply)
    assert.deepEqual(result, {
      code: grpc.status.PERMISSION_DENIED,
      details: "credential lookup failed",
    })
    await registry({ metadata, request }, reply)
    assert.deepEqual(result, {
      code: grpc.status.UNAVAILABLE,
      details: "native socket: no server",
    })
    metadata.set("dagger-object-id", "image")
    await registry({ metadata, request }, reply)
    assert.deepEqual(result, {
      username: "example.com",
      password: "org/image:push",
    })
  })

  const server = new grpc.Server()
  let ctx: Context
  let reply: Buffer

  const target = (id: string) => new Socket(ctx, id as ID)

  before(async () => {
    const schema = loadFileDescriptorSetFromBuffer(
      Buffer.from(descriptor, "base64"),
      { keepCase: true },
    )
    server.addService(
      schema["dagger.stream.v1.Socket"] as grpc.ServiceDefinition,
      {
        Connect(call: grpc.ServerDuplexStream<Message, Message>) {
          assert.equal(call.metadata.get("authorization")[0], "Basic dGVzdDo=")
          const id = call.metadata.get("dagger-object-id")[0]
          if (id === "reject") {
            call.emit("error", {
              code: grpc.status.UNAVAILABLE,
              details: "refused",
            })
            return
          }
          if (id === "wait") return
          const headers = new grpc.Metadata()
          headers.set("dagger-socket-connected", "true")
          call.sendMetadata(headers)
          if (id === "abort") {
            call.write({ data: Buffer.from("partial") }, () => {
              call.emit("error", {
                code: grpc.status.ABORTED,
                details: "process failed",
              })
            })
            return
          }
          if (id === "stall") return
          if (id === "half") {
            call.write({ close_write: true })
            const received: Buffer[] = []
            call.on("data", (msg) => received.push(msg.data))
            call.on("end", () => {
              reply = Buffer.concat(received)
              call.end()
            })
            return
          }
          call.on("data", (msg) => call.write(msg))
          call.on("end", () => {
            call.write({ close_write: true })
            call.end()
          })
        },
      },
    )
    const port = await new Promise<number>((resolve, reject) => {
      server.bindAsync(
        "127.0.0.1:0",
        grpc.ServerCredentials.createInsecure(),
        (err, port) => (err ? reject(err) : resolve(port)),
      )
    })
    ctx = new Context([], new Connection(createGQLClient(port, "test")))
  })

  after(() => {
    closeStreams(ctx.getGQLClient())
    server.forceShutdown()
  })

  it("allocates immediately and reuses the ID for concurrent queries", async () => {
    let created = 0
    const gql = new GraphQLClient("http://session/query", {
      fetch: async (_, init) => {
        const { query } = JSON.parse(String(init?.body))
        if (query.includes("socketListener")) {
          return Response.json({
            data: { socketListener: `l${++created}` },
          })
        }
        assert.match(query, /node\s*\(id:\s*"l1"\)/)
        const node = query.includes("socket ")
          ? { socket: { id: "s1" } }
          : { id: "l1" }
        return Response.json({ data: { node } })
      },
    })
    const client = new Client(new Context([], new Connection(gql)))
    const listener = await client.socketListener()
    assert.equal(created, 1)
    const sock = listener.socket()
    const results = await Promise.all([
      sock.id(),
      listener.id(),
      listener.socket().id(),
    ])
    assert.deepEqual(results, ["s1", "l1", "s1"])
    assert.equal(created, 1)
  })

  it("keeps writing after the server finishes its response", async () => {
    const client = await socket.dial(target("half"))
    assert.equal(await text(client), "")
    const data = Buffer.alloc(512 * 1024, 123)
    client.end(data)
    await once(client, "close")
    assert.deepEqual(reply, data)
  })

  it("reports errors before and after the connection opens", async () => {
    await assert.rejects(socket.dial(target("reject")), {
      code: grpc.status.UNAVAILABLE,
    })
    const client = await socket.dial(target("abort"))
    await assert.rejects(text(client), { code: grpc.status.ABORTED })
  })

  it("cancels a pending dial", async () => {
    const signal = AbortSignal.timeout(100)
    await assert.rejects(socket.dial(target("wait"), { signal }), {
      name: "TimeoutError",
    })
  })

  it("keeps a second connection active when the first writer stalls", async function () {
    // Bun 1.3 accepts all writes to an HTTP/2 stream even when the peer
    // stops reading. Its Node compatibility layer cannot test flow control.
    if (isBun()) this.skip()
    const slow = await socket.dial(target("stall"))
    try {
      let sent = false
      assert.equal(
        slow.write(Buffer.alloc(16 << 20), () => {
          sent = true
        }),
        false,
      )
      await delay(250)
      assert.equal(sent, false)
      const fast = await socket.dial(target("echo"))
      fast.end("hello")
      assert.equal(await text(fast), "hello")
    } finally {
      slow.destroy()
    }
  })

  it("forwards simultaneous connections and closes active clients", async () => {
    const server = await socket.forward(target("echo"))
    const { port } = server.address() as AddressInfo
    const first = connect(port, "127.0.0.1")
    try {
      first.write("hello")
      const [data] = await once(first, "data")
      assert.equal(data.toString(), "hello")
      const second = connect(port, "127.0.0.1")
      if (isBun()) {
        // Bun 1.3 closes both TCP directions on end(), even with allowHalfOpen.
        second.write("world")
        const [reply] = await once(second, "data")
        assert.equal(reply.toString(), "world")
        second.end()
      } else {
        second.end("world")
        assert.equal(await text(second), "world")
      }
    } finally {
      server.close()
    }
    await once(first, "close")
  })

  it("closes forwarding listeners with the session", async () => {
    const server = await socket.forward(target("echo"))
    const closed = once(server, "close")
    closeStreams(ctx.getGQLClient())
    await closed
    assert.equal(server.listening, false)
  })
})

describe("Dagger socket integration", () => {
  it("connects and forwards through the session port", async () => {
    await connection(async () => {
      const target = dag
        .container()
        .from("alpine")
        .asStdioServer({ args: ["tr", "a-z", "A-Z"] })
        .socket()
      const client = await socket.dial(target)
      client.end("hello")
      assert.equal(await text(client), "HELLO")
      const echo = dag
        .container()
        .from("alpine")
        .asStdioServer({ args: ["cat"] })
        .socket()
      const server = await socket.forward(echo)
      try {
        const { port } = server.address() as AddressInfo
        const peer = connect(port, "127.0.0.1")
        peer.write("world")
        const [reply] = await once(peer, "data")
        assert.equal(reply.toString(), "world")
        peer.end()
      } finally {
        server.close()
      }
    })
  })
})

describe("Native socket integration", function () {
  this.timeout(60000)
  it("serves a container and another socket over one session", async () => {
    await connection(async () => {
      const listener = await dag.socketListener()
      const second = await dag.socketListener()
      const sock = listener.socket()
      const [before, id, again] = await Promise.all([
        sock.id(),
        listener.id(),
        listener.socket().id(),
      ])
      assert.equal(before, again)
      assert.notEqual(id, before)
      assert.notEqual(id, await second.id())
      const web = await socket.listen(listener, (stream) => {
        stream.once("data", () => {
          stream.end("HTTP/1.0 200 OK\r\nContent-Length: 5\r\n\r\nhello")
        })
      })
      let received!: (body: string) => void
      const reply = new Promise<string>((resolve) => {
        received = resolve
      })
      const other = await socket.listen(second, async (stream) => {
        stream.end("ready")
        received(await text(stream))
      })
      try {
        const client = await socket.dial(second.socket())
        assert.equal(await text(client), "ready")
        client.end("reply")
        assert.equal(await reply, "reply")
        const service = dag
          .service()
          .withEndpoint(
            "http",
            listener.socket().asServiceEndpoint().withTcpPort(8000),
          )
        const out = await dag
          .container()
          .from("alpine")
          .withServiceBinding("app", service)
          .withExec(["wget", "-qO-", "http://app:8000"])
          .stdout()
        assert.equal(out, "hello")
      } finally {
        await web.close()
        await other.close()
      }
      await assert.rejects(socket.dial(sock), /no server/)
      const next = await socket.listen(listener, (stream) => {
        stream.end()
      })
      assert.equal(await listener.id(), id)
      assert.equal(await listener.socket().id(), before)
      await next.close()
    })
  })
})
