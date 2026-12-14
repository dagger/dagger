import type { GraphQLClient } from "graphql-request"

import { socketAPI } from "../packages/core/streams.js"
import { type Client, type ID, Socket, dag } from "./api/client.gen.js"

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

function sessionOf(sock: Socket | Client) {
  const key = sock["_ctx"].getGQLClient()
  const session = sessions.get(key)
  if (!session) throw new Error("Socket requires a Dagger session")
  return { key, ...session }
}

export const socket = socketAPI<Socket, Client>(
  sessionOf,
  () => dag,
  (source, id) =>
    new Socket(source["_ctx"].copy().selectNode(id, "Socket"), id as ID),
)
