# Host sharing

A **share** says which resources a host lets another host use.
A **route** says which requests a host sends to another host.
Both rules must agree.

## Example

A Linux CI runner needs 1Password access from a developer's laptop.
Both hosts connect to the same trusted engine. Neither host needs to accept
an inbound connection.

```text
  CI runner                            Laptop
  route op to laptop                   share op with CI
       |                                  |
       +------------ engine --------------+
                      |
              Linux containers
```

Run `dagger host id` on each host. This command needs no engine.
Use those IDs in each host's own `~/.config/dagger/config.toml`, or in the
file that `DAGGER_CONFIG` selects.

On the laptop, grant 1Password access to the CI runner.

```toml
[[share]]
with = "<CI host ID>"
allow = ["op"]
```

On the CI runner, select the laptop for 1Password requests.

```toml
[[route]]
match = "op"
to = "<laptop host ID>"
```

Start the share on the laptop. Run the usual command in CI.
Use the same engine address for both commands.

```console
laptop$ dagger --engine "$ENGINE" host share
ci$ dagger --engine "$ENGINE" check
```

For an `op://` secret, the engine asks the laptop. For an `env://` secret,
it asks the CI runner. If the laptop also allows `env`, this alone changes
nothing. The CI runner must add a route to use it.

## Rules

- Each share names one consumer by host ID and lists the resources it can
  use. Multiple rules for the same consumer add permissions.
- Each route names one resource and one provider by host ID.
  This first version supports one provider per session. It rejects routes
  to different providers. The CLI reads routes for each command.
- The engine checks all requested routes when the session starts.
  If the provider is absent or refuses a route, the command fails. An
  older engine that cannot confirm the route also causes an error.
- With no route, requests stay local. The consumer keeps its configuration,
  terminal, prompts and standard streams. A provider serves its own resources
  when it runs `dagger host share`. It cannot forward a guest request.
- For interactive use, run `dagger host share --only op,docker` on a host
  without share rules. Approve each consumer by host ID at the terminal.
  For unattended use, configure explicit share rules.
- Restart the share after you change the grants. Stop it with Ctrl-C.

| Resource | Access |
|---|---|
| `files` | Read and write files, including exports and local Git repositories |
| `secrets` | Use all secret providers, including providers that can run commands |
| `op`, `vault`, `env`, `file`, etc. | Use one secret provider |
| `network` | Use sockets, the SSH agent and tunnels |
| `git` | Use Git credentials and configuration |
| `docker` | Use registry credentials and the local image store |

A grant covers the entire resource. For example, `env` can read any
environment variable. The provider's `[host_policy]` still applies.
Grant only the resources a consumer needs.

## Identity and trust

The host ID is a hash of the public key. The CLI keeps the private key in
`$XDG_STATE_HOME/dagger/host_key`. A CI runner needs the same key on
each run to keep its ID. The host name is for display only.

The provider proves its ID when it starts the share. The consumer proves
its ID before the engine forwards its first request or lists its sessions.
The engine checks the signatures of a random challenge with Ed25519 and
ML-DSA-65. The provider checks the proved ID and the resource on each call.

Both clients must trust the engine. It can see the resources it requests.
The challenge does not bind the proof to a specific engine or session.
Use a private, authenticated connection to the engine.

## Implementation

The provider calls `Query.shareHost(only: ...)` with the union of its
offers. The engine calls this client the holder. The consumer is the guest.
The engine binds the guest's `shared_host` and `shared_host_parts` at
session start. It confirms the binding in the `X-Dagger-Host-Route`
response header. It selects a session service for each resource request.
The consumer cannot change the provider's access rules.

The experimental API returns the provider's host ID. Its `only` argument
limits the offer. Omitting it offers all resources subject to the provider's
grants. The client refuses guest requests without grants or an approval
callback. A client can share once per session.

The engine sends session events to the provider and to other sessions of
the same consumer. `Query.guestSessions` lists the provider's guests or
the consumer's own sessions. The CLI omits command arguments from the
provider's activity log.

| Event | Result |
|---|---|
| Consumer exits normally or presses Ctrl-C | The session ends. |
| Consumer loses its connection | Work in progress can continue. Requests for local resources fail. |
| Consumer reconnects with the same key and route | `dagger host attach --list` lists sessions. `dagger host attach` shows progress. |
| Provider stops sharing | All guest sessions end. |

## Next step

Add Mac execution as a resource when the Mac VM provider is available.
The Mac owner can then grant `mac` to CI. CI can route `mac` to that
host. Linux execution stays on the engine. No pipeline code needs to
select a host.

This draft has no Mac VM provider, routing between engines, or delegation
through an intermediate release host. A release host would need its own
identity and access rules before it could request resources on behalf of CI.
