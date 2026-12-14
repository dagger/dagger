// Reverse gRPC over a connection the SDK opens to the session port.
import * as grpc from "@grpc/grpc-js"
import { connect, type Socket } from "node:net"
import { Duplex, finished } from "node:stream"

type Message = { data?: Buffer; close_write?: boolean }
type Call = grpc.ServerDuplexStream<Message, Message>
type Handler = (stream: Duplex) => void | Promise<void>

interface Session {
  key: object
  address: string
  authorization: string
}

class Accepted extends Duplex {
  constructor(private call: Call) {
    super({ allowHalfOpen: true, autoDestroy: false })
    finished(this, () => this.destroy())
    call.pause()
    call.on("data", ({ data }: Message) => {
      if (data?.length && !this.push(data)) call.pause()
    })
    call.once("end", () => this.push(null))
    call.once("cancelled", () => this.destroy())
    call.once("error", (err: Error) => this.destroy(err))
  }

  _read() {
    this.call.resume()
  }

  _write(
    data: Buffer,
    _encoding: BufferEncoding,
    done: (err?: Error | null) => void,
  ) {
    let offset = 0
    const next = (err?: Error | null) => {
      if (err || offset === data.length) return done(err)
      const chunk = data.subarray(offset, offset + 64 * 1024)
      offset += chunk.length
      this.call.write({ data: chunk }, next)
    }
    next()
  }

  _final(done: () => void) {
    this.call.write({ close_write: true }, done)
  }

  _destroy(err: Error | null, done: (err: Error | null) => void) {
    if (!this.call.cancelled) {
      if (err) this.call.emit("error", err)
      else this.call.end()
    }
    done(err)
  }
}

// Bun reports 101 as an ordinary HTTP response and does not expose the
// upgraded socket. Use the same short handshake on Node.js and Bun. The
// session waits for our acknowledgement before sending any HTTP/2 bytes.
function upgrade(session: Session, transport: Socket) {
  return new Promise<string>((resolve, reject) => {
    let header = ""
    const onClose = () => reject(new Error("Session closed during upgrade"))
    transport.once("error", reject)
    transport.once("close", onClose)
    transport.on("data", onData)
    transport.write(
      [
        "GET /socketServer HTTP/1.1",
        `Host: ${session.address}`,
        `Authorization: ${session.authorization}`,
        "Connection: Upgrade",
        "Upgrade: dagger-socket-v1",
        "",
        "",
      ].join("\r\n"),
    )

    function onData(chunk: Buffer) {
      header += chunk.toString("latin1")
      if (header.length > 16384) {
        reject(new Error("Session upgrade headers too large"))
        return
      }
      if (!header.includes("\r\n\r\n")) return
      transport.off("data", onData)
      transport.off("close", onClose)
      transport.off("error", reject)
      const serverID = /^dagger-socket-server: (\S+)$/im.exec(header)?.[1]
      if (
        !header.startsWith("HTTP/1.1 101 ") ||
        !/^upgrade: dagger-socket-v1$/im.test(header) ||
        !serverID
      ) {
        reject(
          new Error("Socket server upgrade failed: " + header.split("\r\n")[0]),
        )
        return
      }
      resolve(serverID)
    }
  })
}

async function open(session: Session, service: grpc.ServiceDefinition) {
  const url = new URL(`http://${session.address}`)
  const transport = connect(Number(url.port), url.hostname)
  try {
    const serverID = await upgrade(session, transport)
    const handlers = new Map<string, Handler>()
    const registrations = new Set<grpc.ClientDuplexStream<object, object>>()
    const server = new grpc.Server()
    server.addService(service, {
      Connect(call: Call) {
        const key = call.metadata.get("dagger-socket-listener-id")[0]
        const handler = typeof key === "string" && handlers.get(key)
        if (!handler) {
          call.emit("error", {
            code: grpc.status.UNAVAILABLE,
            details: "native socket: no server",
          })
          return
        }
        const headers = new grpc.Metadata()
        headers.set("dagger-socket-connected", "true")
        call.sendMetadata(headers)
        const stream = new Accepted(call)
        stream.on("error", () => stream.destroy())
        Promise.resolve()
          .then(() => handler(stream))
          .catch((err) => stream.destroy(err))
      },
    })
    const injector = server.createConnectionInjector(
      grpc.ServerCredentials.createInsecure(),
    )
    transport.once("close", () => {
      for (const call of registrations) call.cancel()
      handlers.clear()
      servers.delete(session.key)
      injector.destroy()
      server.forceShutdown()
    })
    transport.write(Buffer.of(0))
    injector.injectConnection(transport)
    return {
      serverID,
      handlers,
      registrations,
      close: () => transport.destroy(),
    }
  } catch (error) {
    transport.destroy()
    throw error
  }
}

interface Reverse {
  serverID: string
  handlers: Map<string, Handler>
  registrations: Set<grpc.ClientDuplexStream<object, object>>
  close(): void
}

const servers = new WeakMap<object, Promise<Reverse>>()

export function closeReverse(key: object) {
  void servers.get(key)?.then(
    (server) => server.close(),
    () => {},
  )
}

export async function listen(
  session: Session,
  client: grpc.Client,
  service: grpc.ServiceDefinition,
  method: grpc.MethodDefinition<object, object>,
  id: string,
  handler: Handler,
) {
  let ready = servers.get(session.key)
  if (!ready) {
    ready = open(session, service)
    servers.set(session.key, ready)
    ready.catch(() => servers.delete(session.key))
  }
  const server = await ready
  if (server.handlers.has(id)) throw new Error("socket already has a listener")
  const metadata = new grpc.Metadata()
  metadata.set("authorization", session.authorization)
  const call = client.makeBidiStreamRequest(
    method.path,
    method.requestSerialize,
    method.responseDeserialize,
    metadata,
  )
  server.handlers.set(id, handler)
  server.registrations.add(call)
  const confirmed = new Promise<void>((resolve, reject) => {
    call.once("data", () => resolve())
    call.on("error", reject)
    call.once("end", () =>
      reject(new Error("Registration closed before acknowledgement")),
    )
  })
  const released = new Promise<void>((resolve) => {
    call.once("status", () => {
      server.handlers.delete(id)
      server.registrations.delete(call)
      resolve()
    })
  })
  call.write({ listener_id: id, server_id: server.serverID })
  await confirmed
  return async () => {
    if (!call.writableEnded) call.end()
    await released
  }
}
