// The engine release the bindings beside this file were generated from. A
// session started from them is told to serve this view, so a client resolving
// `@dagger.io/core@<release>` is not handed the view of whatever release
// @dagger.io/session happens to carry.
//
// `releaseCore` overwrites it with the tag being published, because this
// package's npm version *is* the engine release. The placeholder below matches
// package.json's unreleased 0.0.0 and only ever reaches a local build.
export const ENGINE_VERSION = "v0.0.0"
