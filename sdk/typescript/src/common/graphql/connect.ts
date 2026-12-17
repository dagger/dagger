import { GraphQLClient } from "graphql-request"
import { randomUUID } from "node:crypto"

import { ConnectOpts } from "../../connectOpts.js"
import { CLI_VERSION } from "../../provisioning/default.js"
import { createGQLClient } from "./client.js"

/**
 * Execute the callback with a GraphQL client connected to the Dagger engine.
 * It automatically provisions the engine if needed.
 */
export async function withGQLClient<T>(
  connectOpts: ConnectOpts,
  cb: (gqlClient: GraphQLClient) => Promise<T>,
): Promise<T> {
  if (process.env["DAGGER_SESSION_PORT"]) {
    const port = process.env["DAGGER_SESSION_PORT"]
    if (!process.env["DAGGER_SESSION_TOKEN"]) {
      throw new Error(
        "DAGGER_SESSION_TOKEN must be set if DAGGER_SESSION_PORT is set",
      )
    }

    const token = process.env["DAGGER_SESSION_TOKEN"]

    const client = createGQLClient(Number(port), token)
    if (connectOpts.LoadWorkspaceModules) {
      const metadata = JSON.stringify({
        client_id: randomUUID(),
        client_version: CLI_VERSION,
        load_workspace_modules: true,
      })
      client.setHeader(
        "X-Dagger-Client-Metadata",
        Buffer.from(metadata).toString("base64"),
      )
    }
    return await cb(client)
  }

  try {
    const provisioning = await import("../../provisioning/index.js")

    return await provisioning.withEngineSession(connectOpts, cb)
  } catch (e) {
    throw new Error(
      `failed to execute function with automatic provisioning: ${e}`,
      { cause: e },
    )
  }
}
