import { type Client, type ID, Socket, dag } from "./client.gen.js"
import { socketAPI } from "./streams.js"

// @dagger.io/session supplies the connected GraphQL client for both inherited
// and CLI-provisioned sessions. Use its loopback endpoint and authentication.
function sessionOf(sock: Socket | Client) {
  const client = sock["_ctx"].getGQLClient()
  const { headers } = client.requestConfig
  const url = new URL(client["url"])
  const authorization =
    typeof headers === "function"
      ? null
      : new Headers(headers).get("authorization")
  if (url.hostname !== "127.0.0.1" || !url.port || !authorization) {
    throw new Error("Socket requires a Dagger session")
  }
  return { key: client, address: url.host, authorization }
}

export const socket = socketAPI<Socket, Client>(
  sessionOf,
  () => dag,
  (source, id) =>
    new Socket(source["_ctx"].copy().selectNode(id, "Socket"), id as ID),
)
