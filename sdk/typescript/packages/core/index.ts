/**
 * The `@dagger.io/core` entry point: the generated bindings, `core` (also
 * exported as `dag`, its earlier name), and the typed `connect`.
 *
 * Published from this repo because its version is the engine release: the
 * bindings beside this file describe one engine's schema.
 */
import { setEngineVersion } from "@dagger.io/session"

import { ENGINE_VERSION } from "./engineVersion.js"

// On import, so a session started from anywhere — `connect` here, `connection`
// in @dagger.io/connect, which cannot see this package — serves the release
// these bindings were generated from. A module never reaches this: it joins a
// session rather than starting one, and its view comes from its manifest.
setEngineVersion(ENGINE_VERSION)

export * from "./client.gen.js"
// Aliased here because dagger/typescript-sdk's codegen renders client.gen.ts and
// names the client `dag`, which existing code imports and so keeps.
export { dag as core } from "./client.gen.js"
export { connect } from "./connect.js"
export type { CallbackFct } from "./connect.js"
export { socket, gitHTTPAuth, registryAuth } from "./socket.js"
