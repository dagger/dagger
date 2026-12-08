# Host sharing

## Problem

1. **A session can use only its own client's host.** Secrets, credentials, sockets and files come from the client that starts the session. A sandbox, a CI job or a Linux machine cannot borrow them.
2. **A session ends with its client.**

## Solution

A client can **share its host** through the engine. `dagger host share` prints the host ID. The client that shares is the **holder**. A client that runs with `--host ID` is a **guest**: it uses the holder's host. The session of a guest does not need its own client, so the client can disconnect and attach again later.

The host of a client is its machine: files, secrets, credentials, sockets, network, and its user config file. The holder approves each guest host, and sees what each guest uses.

## API

```graphql
extend type Query {
  """
  Share the calling client's host with other clients of this engine.
  Returns the client's host ID. The share ends with the client's session.
  With `only`, the share lends only those parts of the host.
  A client can share one time.
  """
  shareHost(only: [String!]): String!

  """
  List the guest sessions of the calling client's shared host. The holder
  sees every guest session. A guest sees the other sessions of its own host.
  """
  guestSessions: [GuestSession!]!
}

type GuestSession {
  sessionId: String!
  clientId: String!
  command: String!
  hostname: String!
  startedAt: String!
  "A client is connected to the session."
  attached: Boolean!
  "The session has requests in flight."
  running: Boolean!
}
```

A guest asks for a shared host with the client parameter `shared_host`. The engine binds the session when it starts. From then on, each host request of the session's main client goes to one of two hosts: the holder, for the parts that the share lends, or the guest's own client, for the rest.

| Part (`--only`) | What |
|------|------|
| `files` | Workspace files, `host.directory`, exports, local Git repositories |
| `secrets`, or a provider: `env`, `file`, `cmd`, `op`, `vault`, ... | Secrets. LLM credentials follow `secrets`. |
| `network` | Sockets, SSH agent, tunnels |
| `git` | Git credentials and configuration |
| `docker` | Registry credentials of the Docker config (`Container.from`, `publish`, `dockerBuild`), image load into the local image store. The Docker socket is a socket: `network`. |

Without `--only`, a share lends all parts. Two things do not depend on the parts:

- **The holder's user config file.** Every share lends it. The log shows it as the part `config`.
- **The interactive streams stay with the guest:** terminal, prompts, standard input and output, progress and logs. A host service that has no part also stays with the guest.

### Approval and activity log

The engine sends a description of the guest with each call that it routes to the holder:

```go
type GuestCall struct {
    Host, HostID     string // host name (declared), host ID (proved)
    Session, Command string // the guest's session and command line
    Part, Detail     string // "files", "read /src/app"
}
```

The holder's client checks it before it serves the call (`client.Params.OnGuestCall`). `dagger host share` does two things there:

- **Approval.** It asks one time for each new guest host. `--yes` approves every guest host. Without a terminal, the command requires `--yes`. A refused guest gets a permission error on its first host request.
- **Activity log.** It prints one line for each session that starts, detaches or ends, and one line for each thing that a guest host uses: a secret, a directory, a registry. Every line has the same columns: time, guest host, part, detail. A thing that a host uses again has no new line. Lookups (path checks, lists) have no line. Secret values are never in the log.

The engine sends the events of each guest session to the clients that watch it. A client watches when it serves this service (`client.Params.OnGuestSession`):

```proto
service Watcher {
  rpc GuestSession(GuestSessionEvent) returns (Ack);
}
message GuestSessionEvent {
  enum Kind { START = 0; DETACH = 1; END = 2; IDLE = 3; }
  Kind kind = 1;
  string session_id = 2;
  string host = 3;
  string host_id = 4;
  string command = 5;
}
```

- The holder gets the events of every guest session, except `IDLE`. `dagger host share` prints them.
- A guest client gets the events of the other sessions of the same host. `dagger host attach` stops on `IDLE` or `END`.

No command polls. While a question waits for an answer, the other log lines wait too.

The holder's `[host_policy]` still applies to every call.

| Event | Guest session |
|-------|-----------------------------|
| Client exits, or Ctrl-C | Ends |
| Client dies or loses its connection | Detached: requests in flight continue. Requests for the guest's own host fail. |
| Same host returns | `dagger host attach` lists it and shows its progress from the start |
| Holder stops sharing | Ends |

## Host identity

A **host** is an execution context: one user account on one machine, or a CI runner. Its identity is a **host key** in the user's state directory (`$XDG_STATE_HOME/dagger/host_key`, mode 600). The client makes the key when there is none.

- The key is hybrid: Ed25519 and ML-DSA-65 (FIPS 204, post-quantum). A signature is valid only when both are valid.
- The **host ID** is the first 128 bits of the SHA-256 hash of the public key, in base32: 26 characters.
- The host ID replaces the random `stable_client_id`. The engine uses it for the same things: the filesync cache and the Git cache.
- The ID of a shared host is the holder's host ID. It does not change from one share to the next. An engine accepts one share for each host.

| Identifier | Scope | Use |
|---|---|---|
| Host ID | one host key: N for each machine; a key can move to another machine | identity, caches, host sharing |
| `machine_id` | one OS installation | telemetry only |

The engine asks a client to prove its host ID with the session service `HostKey`: it sends a random challenge, and the client signs it.

```proto
service HostKey {
  rpc Prove(ProveRequest) returns (ProveResponse);
}
message ProveRequest { bytes challenge = 1; }
message ProveResponse { bytes public_key = 1; bytes signature = 2; }
```

- The holder proves its ID when it shares.
- A guest proves its ID before its first call to the holder, and before `guestSessions` lists the sessions of its host.
- A guest that cannot prove its ID gets a permission error. Approval, the activity log and `host attach` use only proved IDs.

A client without a key (an SDK in a module, a nested client) has a random ID, as before. It cannot share, and it cannot be a guest.

## CLI

On a laptop, one of:

```console
$ dagger host share                              # the whole host
$ dagger host share --only op,docker --yes      # a part of the host, no question
```

```console
$ dagger host share --only env
Remote access to this host is ON, as host X2FP7MZOX4FBVXKHD63OCCV6EE.
A client of this engine with the ID can use: env, and your user config file.
It uses its own host for the rest.
The command asks you before a new client host has access.

  Run a command on it:  dagger --host X2FP7MZOX4FBVXKHD63OCCV6EE <command>

Press Ctrl-C to stop the access.

22:59:43  sandbox-5     session  J7C35LMY start: dagger --host X2FP7MZOX4FBVXKHD63OCCV6EE api query
Host "sandbox-5" asks for access to this host. Its command: dagger --host X2FP7MZOX4FBVXKHD63OCCV6EE api query
Allow host "sandbox-5"? [y/N] y
22:59:44  sandbox-5     access   approved
22:59:44  sandbox-5     secrets  env://WHO
22:59:45  sandbox-5     session  J7C35LMY end
```

On any other client of the same engine:

```console
$ dagger --host X2FP7MZOX4FBVXKHD63OCCV6EE check
(the terminal closes: the session continues)

$ dagger --host X2FP7MZOX4FBVXKHD63OCCV6EE host attach --list
SESSION   STATE              STARTED  COMMAND
RYGOWQXY  running, detached  41s ago  dagger --host X2FP7MZOX4FBVXKHD63OCCV6EE check

$ dagger --host X2FP7MZOX4FBVXKHD63OCCV6EE host attach
```

## Status

Prototype. The API fields are in the generated SDKs and in the API reference, as experimental.

Not in the prototype:

- A detach key. A client detaches only when it dies or loses its connection.
- A way to cancel one request, or to end one detached session. They end with the share.
- New commands in a session after attach. Attach only shows progress.

## Open Questions

1. **Access control.** Today every client of an engine can use a share, after approval. With proved host IDs, the holder can list the host IDs that have access, and delegate access. The challenge does not name the engine yet: an engine could send a client's proof to another engine. Engines are trusted today.
2. **Routing in the config.** The consumer says where to ask ("for module X, get secrets from host H"). The provider says what it lends, and to which keys. Dagger Cloud only connects the two.
3. **What a setting applies to.** Today the user config applies to the client. Settings for a client, a workspace, a module, a call or an artifact need selectors. Named sets of settings could come back as `[profile.NAME]`.
4. **Terminal.** It is a session attachable today, and the engine sends it to the guest as a special case. An explicit `Terminal` type in the API, with a bidirectional stream, would remove the special case.
5. **Who may attach?** `guestSessions` lists a session only to a guest that proves the same host ID. The telemetry routes of the engine check no token: a client that knows the ID of a session and of its client can read its telemetry.
6. **An empty `only` in an SDK.** The API refuses an empty list. A generated SDK does not send an empty list, so the call lends the whole host. A required argument, or a separate field for the whole host, would remove the trap.
7. **Scope of an ID.** An ID is valid on one engine. In Cloud, a shared host is a named resource and the gateway connects to Cloud.
