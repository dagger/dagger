import { describe, it } from "mocha"
import assert from "node:assert/strict"

import { CLI_VERSION } from "../../provisioning/default.js"
import { withGQLClient } from "./connect.js"

describe("inherited session", () => {
  it("assigns workspace options to a separate client per connection", async () => {
    const env = process.env
    try {
      process.env = {
        ...env,
        DAGGER_SESSION_PORT: "1234",
        DAGGER_SESSION_TOKEN: "secret",
      }
      const connect = () =>
        withGQLClient({ LoadWorkspaceModules: true }, async (client) => {
          const headers = new Headers(
            client.requestConfig.headers as HeadersInit,
          )
          const header = headers.get("X-Dagger-Client-Metadata")
          assert(header)
          const metadata = JSON.parse(Buffer.from(header, "base64").toString())
          assert.equal(metadata.load_workspace_modules, true)
          assert.equal(metadata.client_version, CLI_VERSION)
          assert(metadata.client_id)
          return metadata.client_id
        })
      assert.notEqual(await connect(), await connect())
    } finally {
      process.env = env
    }
  })
})
