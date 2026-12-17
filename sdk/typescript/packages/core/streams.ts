// The engine payload and @dagger.io/core share the same socket transport.
import * as grpc from "@grpc/grpc-js"
import {
  loadFileDescriptorSetFromBuffer,
  type ServiceDefinition,
} from "@grpc/proto-loader"
import { context, propagation } from "@opentelemetry/api"
import { type ListenOptions, Server, type Socket } from "node:net"
import { Duplex, finished } from "node:stream"

import {
  closeReverse,
  listen,
  type Handler,
  type Credential,
} from "./reverse.js"
import { descriptor } from "./stream.gen.js"

interface ConnectionData {
  data?: Buffer
  close_write?: boolean
}

type Call = grpc.ClientDuplexStream<ConnectionData, ConnectionData>

interface Streams {
  client: grpc.Client
  servers: Set<Server>
}

const sessions = new WeakMap<object, Streams>()
const chunkSize = 64 * 1024

function service(name: string) {
  const services = loadFileDescriptorSetFromBuffer(
    Buffer.from(descriptor, "base64"),
    { keepCase: true },
  )
  return services[name] as ServiceDefinition
}

function connectMethod() {
  return service("dagger.stream.v1.Socket").Connect
}

let method: ReturnType<typeof connectMethod> | undefined

export function closeStreams(key: object) {
  closeReverse(key)
  const session = sessions.get(key)
  if (!session) return
  for (const server of session.servers) server.close()
  session.client.close()
  sessions.delete(key)
}

interface Session {
  key: object
  address: string
  authorization: string
}

// A Socket can belong to a different client than the global dag.
export function socketAPI<
  S extends { id(): Promise<string> },
  L extends { id(): Promise<string>; socket(): S },
>(sessionOf: (target: S | L) => Session) {
  function transport({ key, address }: Session) {
    let session = sessions.get(key)
    if (!session) {
      const client = new grpc.Client(
        address,
        grpc.credentials.createInsecure(),
        {
          "grpc.enable_http_proxy": 0,
        },
      )
      session = { client, servers: new Set() }
      sessions.set(key, session)
    }
    return session
  }
  async function resolve(sock: S) {
    const id = await sock.id()
    const session = sessionOf(sock)
    return new Target(transport(session), id, session.authorization)
  }

  async function register(listener: L, handler: Handler) {
    const id = await listener.id()
    const session = sessionOf(listener)
    const close = await listen(
      session,
      transport(session).client,
      service,
      service("dagger.stream.v1.SocketListener").Listen,
      id,
      handler,
    )
    return { close }
  }

  return {
    gitHTTPAuth: {
      /** Check the remote URL before returning credentials. Throw to deny access. */
      serve(listener: L, lookup: (url: string) => Promise<Credential>) {
        return register(listener, { kind: "git", lookup })
      },
    },
    registryAuth: {
      /** Check the host, repository and operation before returning credentials. */
      serve(
        listener: L,
        lookup: (
          host: string,
          repository: string,
          push: boolean,
        ) => Promise<Credential>,
      ) {
        return register(listener, { kind: "registry", lookup })
      },
    },
    /** Serve a socket listener. Await close() before registering it again. */
    async listen(
      listener: L,
      handler: (stream: Duplex) => void | Promise<void>,
    ) {
      return register(listener, { kind: "socket", handle: handler })
    },

    /**
     * Open a byte stream. Use end() to finish writing and keep reading.
     * The signal only limits the time to connect. Use destroy() to abort.
     */
    async dial(
      sock: S,
      options: { signal?: AbortSignal } = {},
    ): Promise<Duplex> {
      options.signal?.throwIfAborted()
      return (await resolve(sock)).dial(options.signal)
    },

    /**
     * Listen on a local TCP port or Unix path and connect each client to sock.
     * The default is a free port on loopback. Closing the server also closes
     * active connections.
     */
    async forward(sock: S, options: ListenOptions = {}): Promise<Server> {
      options.signal?.throwIfAborted()
      const target = await resolve(sock)
      options.signal?.throwIfAborted()
      const server = new Forwarder(target)
      return new Promise((resolve, reject) => {
        server.once("error", reject)
        const closed = () =>
          reject(options.signal?.reason ?? new Error("Listener closed"))
        server.once("close", closed)
        const listen =
          options.path === undefined
            ? { host: "127.0.0.1", port: 0, ...options }
            : options
        server.listen(listen, () => {
          server.off("error", reject)
          server.off("close", closed)
          target.session.servers.add(server)
          server.once("close", () => target.session.servers.delete(server))
          resolve(server)
        })
      })
    },
  }
}

class Target {
  constructor(
    readonly session: Streams,
    private id: string,
    private authorization: string,
  ) {}

  dial(signal?: AbortSignal): Promise<Duplex> {
    signal?.throwIfAborted()
    const metadata = new grpc.Metadata()
    metadata.set("authorization", this.authorization)
    metadata.set("dagger-object-id", this.id)
    propagation.inject(context.active(), metadata, {
      set: (headers, key, value) => headers.set(key, value),
    })

    method ??= connectMethod()
    const call: Call = this.session.client.makeBidiStreamRequest(
      method.path,
      method.requestSerialize,
      method.responseDeserialize,
      metadata,
    )

    return new Promise((resolve, reject) => {
      const abort = () => {
        call.cancel()
        reject(signal?.reason)
      }
      signal?.addEventListener("abort", abort, { once: true })
      const cleanup = () => signal?.removeEventListener("abort", abort)
      call.once("error", reject)
      call.once("status", (status: grpc.StatusObject) => {
        cleanup()
        if (status.code === grpc.status.OK) {
          reject(new Error("Engine did not confirm the socket connection"))
        }
      })
      // A rejected call can send only trailers. Wait for its gRPC error.
      call.once("metadata", (headers: grpc.Metadata) => {
        if (headers.get("dagger-socket-connected")[0] !== "true") return
        cleanup()
        call.off("error", reject)
        resolve(new Connection(call))
      })
    })
  }
}

class Connection extends Duplex {
  private ended = false

  constructor(private call: Call) {
    // Node's async iterator can destroy an auto-closing Duplex at readable
    // EOF even if the writable half is still open.
    super({ allowHalfOpen: true, autoDestroy: false })
    finished(this, () => this.destroy())
    call.pause()
    call.on("data", ({ data, close_write }: ConnectionData) => {
      if (data?.length && !this.push(data)) call.pause()
      if (close_write) this.push(null)
    })
    call.on("error", (err) => this.destroy(err))
    call.once("status", () => {
      this.ended = true
    })
    call.once("end", () => this.push(null))
  }

  _read() {
    this.call.resume()
  }

  _write(
    data: Buffer,
    _encoding: BufferEncoding,
    done: (error?: Error | null) => void,
  ) {
    // Wait for gRPC to accept each chunk before taking more from the writer.
    let offset = 0
    const next = (error?: Error | null) => {
      if (error || offset === data.length) return done(error)
      const chunk = data.subarray(offset, offset + chunkSize)
      offset += chunk.length
      this.call.write({ data: chunk }, next)
    }
    next()
  }

  _final(done: () => void) {
    this.call.once("finish", done)
    this.call.end()
  }

  _destroy(error: Error | null, done: (error: Error | null) => void) {
    // If the server finished writing first, let it consume our last writes
    // before closing the RPC.
    if (!this.ended && !error && this.readableEnded && this.writableFinished) {
      const onStatus = (status: grpc.StatusObject) => {
        clearTimeout(timer)
        done(status.code === grpc.status.OK ? null : new Error(status.details))
      }
      const timer = setTimeout(() => {
        this.call.off("status", onStatus)
        this.call.cancel()
        done(new Error("Timed out waiting for socket close"))
      }, 5000)
      this.call.once("status", onStatus)
      return
    }
    if (!this.ended) this.call.cancel()
    done(error)
  }
}

class Forwarder extends Server {
  private clients = new Set<Socket>()

  constructor(target: Target) {
    super({ allowHalfOpen: true, pauseOnConnect: true }, (local) => {
      local.pause()
      this.clients.add(local)
      const controller = new AbortController()
      local.on("error", () => local.destroy())
      local.once("close", () => {
        this.clients.delete(local)
        controller.abort()
      })
      target.dial(controller.signal).then(
        (remote) => {
          if (local.destroyed) return remote.destroy()
          local.once("close", () => {
            // A normal TCP shutdown can precede the last gRPC write.
            if (!local.readableEnded || !local.writableFinished)
              remote.destroy()
          })
          remote.once("error", () => local.destroy())
          local.pipe(remote).pipe(local)
        },
        () => local.destroy(),
      )
    })
  }

  close(callback?: (error?: Error) => void): this {
    for (const client of this.clients) client.destroy()
    return super.close(callback)
  }
}
