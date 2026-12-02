# Local megamerge branch

Last rebuilt: 2026-12-02.

## Handoff: what “recreate” means

This file is the durable handoff for another agent or machine. A request to “read MEGAMERGE.md and recreate” means: rebuild the local `megamerge` branch from the latest upstream main and the latest retained PR heads, resolve integration conflicts, preserve local work, and update this file. The tables and status statements below are a snapshot from the last rebuild, not current GitHub status. Refresh them before acting. Do not reset to the recorded base or pin to the recorded PR SHAs unless explicitly asked to reproduce that historical snapshot.

Standing preferences:

- Skip builds, tests, full lint suites, and CI polling. The user dogfoods. Lightweight source inspection, `gofmt` on resolutions, `git diff --check`, and ancestry checks are appropriate; report their limits honestly.
- Work locally. Do not push, merge or close PRs on GitHub, rebase their source branches, or move local `main` as part of a recreate.
- Preserve tracked edits, staged changes, untracked files, and existing stashes. Never assume the current machine has the same dirty files listed below. Back up the existing integration branch before replacing it.
- Keep the explicitly dropped changes out: #14345, #14715 (replaced by #15154), #15163, and the local “use artifact agents/editor” override. Do not resurrect the superseded temporary diagnostics commit `598c401a54`; use the current telemetry PR heads.

### Rebuild procedure

1. Inspect the current checkout, remotes, repository instructions, and this file. Locate upstream by URL (`github.com/dagger/dagger`), not just remote name; on the original machine it is `origin`, and `vito` is the fork. Save this document outside the branch being rebuilt and create a timestamped backup ref if a local megamerge exists. An isolated detached worktree is convenient for keeping local edits untouched while integrating.
2. Fetch upstream `main`. Refresh GitHub state, title, head SHA, head branch, and base branch for the PRs in the **Open upstream PRs merged locally** table. Add any newly requested PRs; deduplicate by PR number. The inherited table is history, not a request to merge those PR heads again. Respect explicit exclusions even if their PR state later changes.
3. For each retained open PR, fetch `refs/pull/<number>/head` from upstream to a separate local ref and verify the fetched SHA matches the refreshed metadata. If a PR merged upstream, confirm its merge commit is in the new base and move it to the inherited table. If it closed without merging, inspect its replacement/context rather than silently equating closed with merged or automatically dropping requested work; seek clarification if its intended replacement cannot be established. #15163 is already explicitly dropped.
4. Start from the freshly fetched upstream base and merge retained heads in table order, adjusting for changed PR dependencies. Use separate local merge commits (`git merge --no-ff`) so the included heads remain auditable. Resolve conflicts using the integration notes below and current code. Do not merge the old megamerge wholesale, which would reintroduce dropped or superseded heads. Reusing an unchanged prefix of prior integration commits is fine only when both the upstream base and all heads in that prefix are identical. Otherwise rebuild that portion. Do not reuse entire resolved files across changed inputs without inspecting the differences.
5. Reconcile the **Integration resolutions** and local-only fixes against the resulting source, including clean auto-merges. Check for duplicated helpers and old API references. In particular, preserve the wrapped test-log trace-hint correction documented below even if no Git conflict occurs. Do not blindly cherry-pick old fixes that upstream already includes. A clean merge is not evidence that the code compiles.
6. Verify that the new base and every included head are ancestors of the result. Check the applicable dropped-head exclusions, whitespace, conflict markers, and the source around resolutions. Follow the no-build/no-test preference. Commit only integration changes and this document, with project commit conventions and sign-off. Preserve existing local modifications separately. Switch the local checkout to the completed `megamerge` without overwriting those modifications, and verify they survived; leave local `main` unchanged.
7. Rewrite this document to describe the finished branch: current base, merge order, PR titles and exact heads, local merge commits, inherited/dropped PRs, new resolutions, backup ref, preserved local edits, and actual verification. Keep these handoff instructions and the historical foundation. Report the result and any limitations; do not push.

### Moving between machines

Copy the **latest version of this file** to the new machine, or transfer a Git branch/bundle containing it. The handoff branch is `megamerge` on `vito/dagger`; fetch it explicitly rather than using an older local remote-tracking ref. A clone of upstream `dagger/dagger` alone will not contain this integration document. GitHub access and an authenticated `gh` CLI are needed to refresh PR metadata and fetch heads.

The recorded local merge SHAs and backup refs are useful only if their Git objects were transferred. They are not prerequisites: a fresh clone can reconstruct from upstream PR refs and these notes. No `/tmp/megamerge-*` scripts, JSON state files, previous chat, or local rerere cache are required. Reconstruct the workflow from this document; do not depend on those temporary artifacts.

Uncommitted files are not transported by this document or by pushing a branch. If the working changes listed below are wanted on the other machine, transfer them separately. Their preservation here does not make them part of megamerge or a prerequisite for rebuilding it.

## Current state

Local `megamerge` is rebuilt from freshly fetched `origin/main` at `a94faac4ffb748e7b677b4736812d0a5dbd5a277`. Twenty-two tracked PRs remain open and are merged locally; 69 tracked PRs are inherited from upstream. The refreshed #15320 includes the session-context lifetime fix at `16c779bd44d5`. The fetched upstream base and the preceding 21 PR heads were unchanged, so their integration commits were reused. The full approval/prompt stack is included. The twelve-layer telemetry stack, #15250, and #15283 remain inherited. `origin` is `dagger/dagger`; `vito` is the fork.

The previous branch is preserved at `backup/megamerge-before-rebuild-20261202-114206` (`54101d01f2cd233f1b8b93adfe46dcf5cbe48eb6`). Existing local edits to `dagger.lock` and untracked `dang.toml` and `prompt.dang` were preserved byte-for-byte. The lockfile still includes the existing local override for `ghcr.io/astral-sh/uv:python3.14-alpine`; it remains uncommitted. Original local contents and patch were saved outside the checkout at `/tmp/megamerge-20261202-114204`. All 92 existing stashes were preserved. Local `main` remains at `9f15293b2d3960d9eeee567d2e50bd60dcf0df80`. No upstream PR or source branch was changed, and nothing was pushed. The fork's `megamerge` remains the handoff publication destination when explicitly requested.

## Historical foundation

This branch originally started as `upstream/main` with #14345 merged fast-forward. The original foundation is preserved at `backup/main-before-megamerge-20261004` (`fb1ca4d899c27040e9e28b16340a276d9924bb50`). The integration branch was later renamed `megamerge`. #14479 corrects the original request for #11479.

The twelve-layer engine telemetry stack supersedes #14345; its older terminal disk cache, primary-output spool, and archive implementation are not separately merged. Closed #14715 is replaced by #15154. The local “use artifact agents/editor” override remains dropped.

## Dropped PR

[#15163](https://github.com/dagger/dagger/pull/15163) is closed and was explicitly dropped from the merge set. Its former head `efcfc7a313d6dac37690e60b27bd18745ada7d94` is not an ancestor of this rebuild. The approval stack now starts with #15169 against main. Current host-secret and hostless-client behavior comes from the refreshed stack; the old #15163 integration was not reapplied.

## Open upstream PRs merged locally

Rows are in merge order. #15297 extends #14393 at the top of the approval/prompt stack. GitHub state, titles, bases, and heads were refreshed for this rebuild and open heads were rechecked after integration.

| PR | Title | Head branch | PR base | Included head | Local merge |
| --- | --- | --- | --- | --- | --- |
| [#14545](https://github.com/dagger/dagger/pull/14545) | workspace: cap captured bundles, drop the split-and-rejoin | `vito/cap-capture-bundles` | `main` | `78d02073a740498671cd357c3dfc561ffcd7b8d7` | `006845525d7a` |
| [#14997](https://github.com/dagger/dagger/pull/14997) | Tidy the agent roster: lineage for nested clients, focus-relative strip | `agent-roster-lineage` | `main` | `2795597fa65dbf5032dd3106f064792482cd6768` | `738d0de36759` |
| [#15169](https://github.com/dagger/dagger/pull/15169) | engine: scoped approval grants (once/session/forever) | `approval-grants` | `main` | `2e1b432fac1eb2f399aa36aa1fdb56a7f6ae00ad` | `b019e92dfc3d` |
| [#15171](https://github.com/dagger/dagger/pull/15171) | idtui: inline approvals under the asking tool call | `approval-inline-tui` | `approval-grants` | `ffd6271292d4ded16f69ff142191bc94a6517143` | `20b5b8f2d301` |
| [#15172](https://github.com/dagger/dagger/pull/15172) | engine: ask before agents read host secrets | `approval-secrets` | `approval-inline-tui` | `ef5ff9350d465a39bde89b41add92d0f2461c7dc` | `0f61bf8a44e2` |
| [#15173](https://github.com/dagger/dagger/pull/15173) | core: ask before using the user's Git identity | `approval-git-identity` | `approval-secrets` | `6cf6e339d23b177d10b6b7baeab7d986ce7fd672` | `7575c51ac417` |
| [#15174](https://github.com/dagger/dagger/pull/15174) | idtui: desktop notifications for approvals and turn ends | `tui-notifications` | `approval-git-identity` | `5108efafbbb4755167218967222809e577767b6f` | `f42de2ac9529` |
| [#15175](https://github.com/dagger/dagger/pull/15175) | engine: only prompt for default-branch pushes | `push-default-branch-only` | `tui-notifications` | `6e793f21e6fafa38f7206dd59800ef2765373a32` | `7692a2dd3758` |
| [#15178](https://github.com/dagger/dagger/pull/15178) | engine: route every engine prompt through the prompt broker | `prompt-broker` | `push-default-branch-only` | `0d35f686fe0179af702a7e2447f4e3014f5b69a6` | `7dfc23ad65d4` |
| [#15179](https://github.com/dagger/dagger/pull/15179) | core: add Query.prompt | `prompt-api` | `prompt-broker` | `4753398bc8fb389919dbab9cf46d808a3ea04389` | `10dc059c4e68` |
| [#14393](https://github.com/dagger/dagger/pull/14393) | engine: ask nested CLIs that own their host | `vito/nested-cli-prompts` | `prompt-api` | `4eb4659510d711d6c53192f71052c1f2ea71c478` | `4c0be7b1a9b2` |
| [#15244](https://github.com/dagger/dagger/pull/15244) | core: glob workspace trees without a select | `workspace-glob-memory` | `main` | `8b86656053ced843d7bd18e6ec2ab8a6ec706d3f` | `6ef63ca0ebaa` |
| [#15245](https://github.com/dagger/dagger/pull/15245) | core: bound search results and memory | `search-safeguards` | `main` | `919623586705eb3a6948f21a38f837b0aa1c843f` | `02a48161334c` |
| [#15271](https://github.com/dagger/dagger/pull/15271) | TUI: interleave agent logs; scope agent-local spans to their tab | `tui-interleave-agent-logs` | `main` | `8b9ac2f3d67c82394d51e5f862bfdcd434b260ef` | `b2ab52004e68` |
| [#15297](https://github.com/dagger/dagger/pull/15297) | engine: ask the owner before agents reach host sockets, ports, SSH keys | `approval-host-sockets` | `vito/nested-cli-prompts` | `1cf7b3a666531529795d48360bff935f1278f2b1` | `75143e911618` |
| [#15295](https://github.com/dagger/dagger/pull/15295) | telemetry: deliver call payloads of untraced calls | `untraced-call-payloads` | `main` | `5c5d7239615db0b15caea9f554a7a6db1b57d41a` | `0c9d45f00261` |
| [#15292](https://github.com/dagger/dagger/pull/15292) | idtui: distinguish tests awaiting attribution | `fix-folded-test-attribution-15293` | `main` | `17f58408221e8d6c7d947d376397b823aa87462d` | `3b78351d4d5f` |
| [#15291](https://github.com/dagger/dagger/pull/15291) | engine: bound live span query frames by encoded size | `fix/live-span-query-frame-bytes-e4fa1f2` | `main` | `e4fa1f24b83bea6e4519ff0e2725b2b5545efd4d` | `27257ca184d8` |
| [#15282](https://github.com/dagger/dagger/pull/15282) | core: record request-scoped provider usage | `feat/request-scoped-llm-usage` | `main` | `3b0800fbd3edfff58fdbd10118c1d188fa0d2492` | `3f5f857ac3dd` |
| [#15322](https://github.com/dagger/dagger/pull/15322) | dagui: credit late parents without per-span walks | `dagui-late-parent-walks` | `fix-folded-test-attribution-15293` | `50a9963af50a523522c086acb01a8a616a8d16ac` | `0604baeb4415` |
| [#15324](https://github.com/dagger/dagger/pull/15324) | dagui: invalidate scoped test views by ancestry | `dagui-scoped-test-view-invalidation` | `main` | `853b510b493d2c403efbff8ba8281ebe537dbe9d` | `599699b628f9` |
| [#15320](https://github.com/dagger/dagger/pull/15320) | agent: close the engine session while idle | `agent-idle-disconnect` | `main` | `16c779bd44d5524cf6a3fd85d16d55bbb5d96fda` | `f8a48cf66e30` |

## Integration resolutions

- #14997 against landed Dang tools: preserve agent lineage, inert attachables, and caller agent identity in client scope snapshots, metadata reconstruction, cloning, and delegation. Both conflict inputs for `engine/client_scope.go` were identical to the prior rebuild, so its inspected resolution was reused.
- #15171 against #14997: combine inline approval indicators with the focus-relative roster. Include approval generation in memoization and bubble hidden agents' pending approvals to the nearest visible ancestor's needs-you count.
- #15172 now carries the resource-lifetime and function-error resolution in its rebased PR head and merges cleanly. Preserve the combined behavior: retain both `FunctionCall.borrowed` and `FunctionCall.ownerSecretRead` with their respective helpers and imports. Keep upstream `functionCallReturnError` alongside `declineOwnerSecretReuse`; error origin handling and secret-derived cache restrictions serve separate purposes. Preserve the new module-process call-digest handling.
- #14393 carries the CLI test import resolution in its rebased PR head. Its new nested-attachables capability marker conflicted with upstream interrupt endpoint constants in `engine/consts.go`; preserve both groups. Keep both the `log/slog` alias and `os/exec` imports in `internal/cmd/dagger/engine_test.go`.
- Retained local-only fix `6bad45f91b4b8596464de8b54a6182796aa79eb5` (formerly `2db81f88f0a287eaf868dcebe6ca7186bf7b973e`): in `focusAgentThen`, the call-history fetch callback must retry against `fe.agentRosterOrder()`, not `fe.agentRosterEntries()`. Upstream's lazy recipe fetch auto-merges cleanly with #14997, but searching only visible tabs silently loses requests to focus hidden agents reached by cycling or ID. Reapply this adaptation when rebuilding if the source still needs it.
- Now inherited from #14474/#14464 and telemetry: nested tool output, ReadTrace transcript summaries and transcript-view pointers, hidden sub-agent conversations, on-demand TUI log reads, and the single `subAgentConversationPointer` helper. These no longer require local merge resolutions.
- Now inherited from #15182: streaming tool arguments, framed-rollup width fitting alongside `TraceCommand`, unloaded-log search and reflow coverage, and the wrapped test-log API correction. In `dagql/idtui/frontend_tests.go`, `TestView.renderTestSummaryLogs` calls `errorWindowLines(out, rows, indent, tv.TraceCommand, traceLogsHintTarget(entry.span))` in its `final && wrap` branch. Do not reintroduce stale `tv.TraceID` or `cloudLogsHintTarget` references or blindly cherry-pick historical fix `6e0eedfe0dbda6df0dd325f43c56176c9175226e`.
- Inherited from telemetry: sequential full archive replay without an index alongside indexed reads; checkpoint recovery and conversation salvage alongside ReadTrace transcripts; bounded row-ID deduplication with replay-warning state and placement-aware filtering. These were not reapplied from old integration commits.

- #15271 against the approval/notification stack: keep both pending-approval state and interleaved-log state in the frontend, plus both the terminal-focus listener and primary-log timestamp setup. The log segments contribute to `topGapCounts`, preserving approval row positions.

- #15174 user-config documentation: retain both upstream’s stop-timeout section and the PR’s desktop-notification section. Frontend resolutions retain upstream’s graceful/forced interrupt handling alongside approvals and interleaved logs.

- #15320 against #14997: retain both the agent-lineage helpers (`linkAgentParents`, `agentParent`, `noteAgentAncestry`) and the parked-session helpers (`SetSessionParked`, `newerAgentRecord`) in `dagql/dagui/agents.go`. Keep both `agentAncestryGaps` and `parkedSessions` in `DB`. The automatically merged session code retains nested-client prompt ownership and agent-scoped log/span attribution.

## Current additions and retained fixes

- #15320 now includes `16c779bd44d5` (`agent: keep the session context while connected`). The previous head canceled the host services' context immediately after connecting, which could make workspace snapshot SSH discovery fail with the misleading “OpenSSH is required” error. The session now retains its context after `Connect` returns and ends it after session close; cancellation of the caller only bounds the connection attempt. The upstream regression tests for context survival and connection cancellation are included but were not run locally.

- #15324 invalidates scoped test views by ancestry and refreshes status-only aggregates in place. It merged cleanly with #15292 and #15322.
- #15320 closes idle agent engine sessions after `--idle-disconnect` (default 15 minutes) and reconnects on input, restoring agents under the same trace. Its stated limitations remain: reconnectable sessions retain full CLI telemetry instead of folding spans or loading display text on demand, and the engine archive retains only the latest session's history after rejoin. Resumed, nested, and pinned-client sessions do not park. No runtime validation was performed in this integration.


- #15322 (based on #15292) credits late parents without repeating per-span ancestry walks, reusing walk scratch space and memoizing ancestor reachability. It merged cleanly with the roster, folded-test attribution, and interleaved-log integrations.

- The refreshed stack includes lease-bound Git push authorization, the prompt API version gate at `v1.0.0-beta.31`, and SSH-agent authorization that returns the owner checkout remote for restored hostless calls. These come from the current PR heads.

- #15283 is now inherited from upstream: Catwalk v3, provider model defaults, reasoning metadata, and Responses transport handling. Do not separately merge its old head.
- Retained additions: #15297 adds host socket, port, and SSH-agent approval atop #14393; #15295 delivers untraced call payloads and parents bare nested queries; #15292 labels tests awaiting attribution; #15291 bounds live span query frames by encoded size; #15282 records request-scoped provider usage.
- #15295 preserves the nested-client prompt integration: the handler uses `hostedRequest(tracedRequest(req))` and retains nested-client ownership metadata. #15282 integrates with the provider models already landed through #15283.

- #15250 is now inherited from upstream, including folded-span search and opt-in DB update tracking. Its PR head is not separately merged.
- #15271 interleaves primary-span logs with the agent conversation and scopes agent-owned spans to the focused tab (including its workers). Its exact head and local merge are recorded above.
- #15244 (core: glob workspace trees without a select) and refreshed #15245 (core: bound search results and memory, now with updated API documentation) merged cleanly against the refreshed base and approval stack.
- The former `./hack/dev` builder-pin workaround is retired. Upstream now uses `dagger/go@v0.5.0` (`262b66dc9683ed6c2bcd55a8f5b85eff62b1c152`) in configuration and generated clients. GitHub ancestry confirms this release contains the linker-quoting fix from [dagger/go#107](https://github.com/dagger/go/pull/107), merged as `c40d1b4e410657d7cf3a04f358566263c2904cef`. The five local override files were checked to contain only the known pin substitutions, then replaced by upstream versions. Do not restore the old `8aba399bd27ba46ab51eb9011e9a75a1c85f338a` overrides. No dev build was run.
- #15202 (core: dedupe and bound schema builder memos) is now inherited from upstream; its old head is not separately merged.
- #14393 has been reworked as “engine: ask nested CLIs that own their host” and now depends on `prompt-api` (#15179). Its latest head was merged after the refreshed approval/prompt stack, replacing the earlier standalone nested-CLI prompt integration.
- #15178 routes every engine prompt through the prompt broker; #15179 adds Query.prompt. The approval stack includes scoped grants, inline approvals, secret-access and Git identity approval, desktop notifications, and default-branch push policy. It remains based away from explicitly dropped #15163.
- #14545 retains its unused-import and core SDK fixture fixes; #14997 retains its roster complexity cleanup. The full telemetry implementation and streaming-tool-argument support come from the upstream base.

## PRs inherited from upstream

The merge commits of these 69 tracked PRs are ancestors of the recorded base.

| PR | Title | Upstream merge |
| --- | --- | --- |
| [#14167](https://github.com/dagger/dagger/pull/14167) | fix(git): hold mirror locks only to copy objects out | `e119a8df8133` |
| [#14400](https://github.com/dagger/dagger/pull/14400) | perf(git): commit remote workspaces natively | `a34d69b2fcae` |
| [#14401](https://github.com/dagger/dagger/pull/14401) | perf(git): reuse approved host history on demand | `913c0faee9ff` |
| [#14427](https://github.com/dagger/dagger/pull/14427) | fix(workspace): handle SSH module source URLs | `228637c644f3` |
| [#14433](https://github.com/dagger/dagger/pull/14433) | fix(git): resolve missing refs through the upstream | `e2af618b27b8` |
| [#14448](https://github.com/dagger/dagger/pull/14448) | fix(git): keep plumbing output out of span logs | `30b6955ebc62` |
| [#14460](https://github.com/dagger/dagger/pull/14460) | mcp: record tool changesets as workspace patches | `f72cf717cb05` |
| [#14463](https://github.com/dagger/dagger/pull/14463) | core/llm: map effort to thinking budget on Haiku | `6425d070f895` |
| [#14465](https://github.com/dagger/dagger/pull/14465) | llm: send configuration once, in client metadata | `cf29e0e02e86` |
| [#14466](https://github.com/dagger/dagger/pull/14466) | core: apply, diff and merge changesets by their layers | `18504114ce90` |
| [#14473](https://github.com/dagger/dagger/pull/14473) | core: record tool state field-wise, not as its producing call | `b51271016844` |
| [#14479](https://github.com/dagger/dagger/pull/14479) | agent: fix subagent compact/branch and OTLP crash | `e9f9a3781044` |
| [#14488](https://github.com/dagger/dagger/pull/14488) | fix(core): let agents read private git URLs | `16155cdcae4b` |
| [#14498](https://github.com/dagger/dagger/pull/14498) | core/mcp: lift list-of-object tool args | `3fc43ec342d4` |
| [#14500](https://github.com/dagger/dagger/pull/14500) | core/mcp: run continuations in written position | `2228177a1c3d` |
| [#14504](https://github.com/dagger/dagger/pull/14504) | engine: don't log redirected withExec stdout/stderr | `69ac0c250395` |
| [#14514](https://github.com/dagger/dagger/pull/14514) | fix(core): resume agent sessions from private SSH checkouts | `33c6a589eae4` |
| [#14516](https://github.com/dagger/dagger/pull/14516) | workspace: carry user config in snapshots, add Workspace.withUserConfig | `2520b10e5a32` |
| [#14530](https://github.com/dagger/dagger/pull/14530) | workspace: prepare SSH auth for export destination | `0c586690122c` |
| [#14531](https://github.com/dagger/dagger/pull/14531) | workspace: freeze Git workspaces as-is, bound embedded patches | `d84226110e84` |
| [#14541](https://github.com/dagger/dagger/pull/14541) | archive: tolerate a single oversized row | `91111cb8ff7f` |
| [#14542](https://github.com/dagger/dagger/pull/14542) | core: make workspace mounts writable | `ca60691bf322` |
| [#14546](https://github.com/dagger/dagger/pull/14546) | engine: keep handler error status codes; let nested clients read archives | `529efc519917` |
| [#14548](https://github.com/dagger/dagger/pull/14548) | tui console: salvage agents from broken traces | `a0a9b1f54b31` |
| [#14550](https://github.com/dagger/dagger/pull/14550) | idtui: stop live updates from scaling with session size | `55096f78e775` |
| [#14576](https://github.com/dagger/dagger/pull/14576) | core: speed up workspace git checkouts, pulls and merges | `1659c5690daa` |
| [#14618](https://github.com/dagger/dagger/pull/14618) | idtui: keep the render loop responsive on huge traces | `ca1912936ced` |
| [#14620](https://github.com/dagger/dagger/pull/14620) | dagui: cut span memory by more than half | `90f71a27c627` |
| [#14633](https://github.com/dagger/dagger/pull/14633) | dagui: place RowsView spans by local rules, not walk order | `0e3dd62eb490` |
| [#14634](https://github.com/dagger/dagger/pull/14634) | dagui: build only the trees a view shows; drop pacing | `f9d7e23a3272` |
| [#14637](https://github.com/dagger/dagger/pull/14637) | agents: compose expertise with owning identity | `6c28af7993e2` |
| [#14703](https://github.com/dagger/dagger/pull/14703) | Print the patch when a generator's /stale check fails | `ef5b22d62674` |
| [#14712](https://github.com/dagger/dagger/pull/14712) | git: add GitCommit.treeSHA and diff changes with diff-tree | `18d51f8291ea` |
| [#14716](https://github.com/dagger/dagger/pull/14716) | idtui: render markdown with glamour v2 | `62ea36621aaf` |
| [#14719](https://github.com/dagger/dagger/pull/14719) | idtui: skip agent roster rebuild when unchanged | `0ba7c4c7c291` |
| [#14739](https://github.com/dagger/dagger/pull/14739) | dagui: scope test views via the ancestry index | `49065f5de3d0` |
| [#14891](https://github.com/dagger/dagger/pull/14891) | core: name modules by version, GraphQL-style field casing | `7e9eaacc376e` |
| [#14895](https://github.com/dagger/dagger/pull/14895) | core: rename the core API to GraphQL casing | `7e9eaacc376e` |
| [#14902](https://github.com/dagger/dagger/pull/14902) | core: version entrypoint modules via dang.toml | `7e9eaacc376e` |
| [#14930](https://github.com/dagger/dagger/pull/14930) | engine: send Cloud metrics with delta temporality | `49caafb5af34` |
| [#14958](https://github.com/dagger/dagger/pull/14958) | core: version Dang modules via dang.toml, one Dang library | `7e9eaacc376e` |
| [#14959](https://github.com/dagger/dagger/pull/14959) | core: add clientVersion to client schemas | `7e9eaacc376e` |
| [#14996](https://github.com/dagger/dagger/pull/14996) | core: add ModuleSource.naming for SDK codegen | `7e9eaacc376e` |
| [#15053](https://github.com/dagger/dagger/pull/15053) | agent: integrate provider setup and fix model switching | `a45241b20a5e` |
| [#15058](https://github.com/dagger/dagger/pull/15058) | agent: handle slash commands outside prompt queues | `a45241b20a5e` |
| [#15080](https://github.com/dagger/dagger/pull/15080) | Fresh `dagger check -l` of dagger/dagger in under 5 s: per-package Go builds, a pre-warmed engine cache, and faster module loading and check planning | `99773d51b765` |
| [#15100](https://github.com/dagger/dagger/pull/15100) | cli: fix memory, duplicate logs and dropped collector spans; fix two dagger check reports | `ce1dcebcd55a` |
| [#15128](https://github.com/dagger/dagger/pull/15128) | dang: bump vito/dang to v2.4.1 | `057dd6458b5c` |
| [#15138](https://github.com/dagger/dagger/pull/15138) | git: fetch to expand short SHAs, and record the full SHA | `917e4e2ba87d` |
| [#15156](https://github.com/dagger/dagger/pull/15156) | llm: add DangCheck and DangEval builtin tools | `2a385e9049da` |
| [#15164](https://github.com/dagger/dagger/pull/15164) | Render Dang tool calls as code in dagger agent | `2a385e9049da` |
| [#14793](https://github.com/dagger/dagger/pull/14793) | telemetry: engine store and Cloud as equivalent trace sources | `d8e43b54632d` |
| [#14794](https://github.com/dagger/dagger/pull/14794) | telemetry: retain every session's telemetry by trace | `d8e43b54632d` |
| [#14795](https://github.com/dagger/dagger/pull/14795) | telemetry: lazy historical log display for agent -r | `d8e43b54632d` |
| [#14796](https://github.com/dagger/dagger/pull/14796) | telemetry: on-demand live log reads, presence push, search | `d8e43b54632d` |
| [#14797](https://github.com/dagger/dagger/pull/14797) | telemetry: hand the CLI's own telemetry to the engine; engine alone publishes to Cloud | `d8e43b54632d` |
| [#14798](https://github.com/dagger/dagger/pull/14798) | telemetry: live TUI reads log bodies on demand | `d8e43b54632d` |
| [#14799](https://github.com/dagger/dagger/pull/14799) | telemetry: settle live log exit with the barrier; interruptible reads | `d8e43b54632d` |
| [#14800](https://github.com/dagger/dagger/pull/14800) | telemetry: bound TUI log memory, page and search unloaded logs | `d8e43b54632d` |
| [#15019](https://github.com/dagger/dagger/pull/15019) | telemetry: resume agents without backfilling history | `d8e43b54632d` |
| [#15023](https://github.com/dagger/dagger/pull/15023) | telemetry: read one-shot log queries by index | `d8e43b54632d` |
| [#15154](https://github.com/dagger/dagger/pull/15154) | core: read agent transcripts with ReadTrace | `d8e43b54632d` |
| [#15184](https://github.com/dagger/dagger/pull/15184) | telemetry: dedupe live log rows by row ID | `d8e43b54632d` |
| [#14474](https://github.com/dagger/dagger/pull/14474) | core/mcp: keep nested output in tool results | `00223de1e824` |
| [#14464](https://github.com/dagger/dagger/pull/14464) | core/mcp: keep sub-agent chats out of tool results | `35dc8331966f` |
| [#15182](https://github.com/dagger/dagger/pull/15182) | idtui: render tool calls while args stream | `ff79c03d26e1` |
| [#15202](https://github.com/dagger/dagger/pull/15202) | core: dedupe and bound schema builder memos | `195e4ff7bae2` |
| [#15250](https://github.com/dagger/dagger/pull/15250) | dagui: fold spans the CLI never renders | `e13e9a4fe3cd` |
| [#15283](https://github.com/dagger/dagger/pull/15283) | llm: refresh Catwalk and provider models | `ba6b630b0bfb` |


## Validation and limits

Verified that the fetched base and all twenty-two captured open PR heads are ancestors of the rebuilt branch, with each head recorded as the second parent of its own local merge commit. All 69 inherited PR merge commits are ancestors of the base. The base and the first 21 retained heads matched the previous rebuild exactly, so their integration commits and resolutions were reused. #15320 was rebuilt at its refreshed head; its two conflicting files reused the previous lineage/parking resolutions only after both conflict input blobs matched exactly. The retained hidden-agent focus fix was reapplied. The updated session-context lifetime code was inspected, and open PR states and heads were rechecked after integration. This confirms inclusion of the fix, not runtime verification of the reported SSH failure.

Checked that the dropped heads of #14345 (`9cdc9a698c4ad5dde180b4f1fded158374837de2`), #14715 (`8be12a16bfac965cc1ec0ee58c108b29caf9d87f`), and #15163 (`efcfc7a313d6dac37690e60b27bd18745ada7d94`) remain outside the result's ancestry. The superseded diagnostics commit `598c401a54` and known artifact-editor overrides `2806c8cdf7` and `30f276b6ec` are also absent.

Git whitespace checks passed. Files changed from the base contain no conflict markers or duplicate top-level Go function names within a file (excluding legal repeated `init` declarations). Resolved Go files were formatted and inspected; stale wrapped-log API names are absent. Local edits were reapplied, local `main` is unchanged, and all existing stashes are intact.

No builds, tests, full lint suite, or CI polling were run, per the dogfooding preference. These source checks do not establish compilation or runtime correctness. Nothing was pushed.
