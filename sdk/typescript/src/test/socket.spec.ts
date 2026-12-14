import * as grpc from "@grpc/grpc-js"
import { loadFileDescriptorSetFromBuffer } from "@grpc/proto-loader"
import { after, before, describe, it } from "mocha"
import assert from "node:assert/strict"
import { once } from "node:events"
import { type AddressInfo, connect } from "node:net"
import { text } from "node:stream/consumers"
import { setTimeout as delay } from "node:timers/promises"

import { descriptor } from "../../packages/core/stream.gen.js"
import { closeStreams } from "../../packages/core/streams.js"
import { dag, Socket, type ID } from "../api/client.gen.js"
import { Context } from "../common/context.js"
import { createGQLClient } from "../common/graphql/client.js"
import { Connection } from "../common/graphql/connection.js"
import { connection } from "../connect.js"
import { socket } from "../socket.js"

interface Message {
  data?: Buffer
  close_write?: boolean
}

describe("Socket transport", function () {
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
          const id = call.metadata.get("dagger-socket-id")[0]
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

  it("keeps a second connection active when the first writer stalls", async () => {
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
      second.end("world")
      assert.equal(await text(second), "world")
    } finally {
      server.close()
    }
    await once(first, "close")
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
      const server = await socket.forward(target)
      try {
        const { port } = server.address() as AddressInfo
        const peer = connect(port, "127.0.0.1")
        peer.end("world")
        assert.equal(await text(peer), "WORLD")
      } finally {
        server.close()
      }
    })
  })
})
