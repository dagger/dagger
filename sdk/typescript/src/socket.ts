import type { GraphQLClient } from "graphql-request"

import { socketAPI } from "../packages/core/streams.js"
import type { Socket, SocketListener } from "./api/client.gen.js"

const sessions = new WeakMap<
  GraphQLClient,
  { address: string; authorization: string }
>()

export function registerSession(
  client: GraphQLClient,
  port: number,
  authorization: string,
) {
  sessions.set(client, { address: `127.0.0.1:${port}`, authorization })
}

function sessionOf(sock: Socket | SocketListener) {
  const key = sock["_ctx"].getGQLClient()
  const session = sessions.get(key)
  if (!session) throw new Error("Socket requires a Dagger session")
  return { key, ...session }
}

const api = socketAPI<Socket, SocketListener>(sessionOf)

export const gitHTTPAuth = api.gitHTTPAuth
export const registryAuth = api.registryAuth
export const socket = {
  listen: api.listen,
  dial: api.dial,
  forward: api.forward,
}
