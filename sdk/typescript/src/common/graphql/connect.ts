import { GraphQLClient } from "graphql-request"

import { closeStreams } from "../../../packages/core/streams.js"
import { ConnectOpts } from "../../connectOpts.js"
import { createGQLClient } from "./client.js"

/**
 * Execute the callback with a GraphQL client connected to the Dagger engine.
 * It automatically provisions the engine if needed.
 */
export async function withGQLClient<T>(
  connectOpts: ConnectOpts,
  cb: (gqlClient: GraphQLClient) => Promise<T>,
): Promise<T> {
  async function run(client: GraphQLClient) {
    try {
      return await cb(client)
    } finally {
      closeStreams(client)
    }
  }

  if (process.env["DAGGER_SESSION_PORT"]) {
    const port = process.env["DAGGER_SESSION_PORT"]
    if (!process.env["DAGGER_SESSION_TOKEN"]) {
      throw new Error(
        "DAGGER_SESSION_TOKEN must be set if DAGGER_SESSION_PORT is set",
      )
    }

    const token = process.env["DAGGER_SESSION_TOKEN"]

    return await run(createGQLClient(Number(port), token))
  }

  try {
    const provisioning = await import("../../provisioning/index.js")

    return await provisioning.withEngineSession(connectOpts, run)
  } catch (e) {
    throw new Error(
      `failed to execute function with automatic provisioning: ${e}`,
      { cause: e },
    )
  }
}
