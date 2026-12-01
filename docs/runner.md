# Run a Beekeeper runner

A runner names the registered runner it is and reads its bearer from a
token file on every request ([who calls](runner-api.md#who-calls)).

```yaml
serverURL: https://beekeeper.example.org
organization: example
name: laptop
tokenFile: beekeeper.token
readingsFile: readings.yaml
```

File paths are relative to the configuration file. HTTPS uses the system trust
store. A loopback server may use HTTP. Replace the token file, atomically,
before the token expires: the runner reads it on every request and wakes when
it changes.

## A local runner

A local runner authenticates as its host. Register it once with the host's
own token ([register](runner-api.md#register-and-deregister)), then write the
host's current Beekeeper-audience ID token to `tokenFile`, readable only by
the host. Anything that holds that token can act as the host's runners.

## A cluster runner

A cluster runner authenticates as its ServiceAccount. The host registers it
once, with their own token, as `kind: cluster` bound to a ServiceAccount in
the organization's namespace:

```json
{"organization": "example", "name": "builder", "kind": "cluster", "serviceAccount": "beekeeper-runner", "slots": 2}
```

The runner runs in a Deployment in that namespace whose pod mounts a
projected ServiceAccount token for Beekeeper's audience (`oidc.audience`).
The kubelet renews the token before it expires:

```yaml
spec:
  serviceAccountName: beekeeper-runner
  automountServiceAccountToken: false
  containers:
    - name: runner
      args: [runner, --config, /etc/beekeeper/runner.yaml]
      volumeMounts:
        - {name: beekeeper-token, mountPath: /var/run/secrets/beekeeper, readOnly: true}
  volumes:
    - name: beekeeper-token
      projected:
        sources:
          - serviceAccountToken:
              audience: beekeeper
              expirationSeconds: 3600
              path: token
```

Set `tokenFile: /var/run/secrets/beekeeper/token` in the runner's
configuration. The runner reaches Beekeeper at the same `serverURL` as other
runners. As its ServiceAccount, it may update its own offer with
`POST /register` and deregister itself.

A cluster runner holds no person's token. Its host check uses the host's
identity as of their last registration of the runner, so the host registers
it again after their groups change. A refused host is checked again every
minute.

## Executors

```sh
beekeeper runner --config runner.yaml --executor fake
```

The built-in `fake` executor holds an accepted task for one second, then reports
`Succeeded` with a synthetic result. It supports cancellation. It is the default
for this release and is intended for testing placement.

Use `--executor local` to run sessions on the host's Docker Engine.
See the [local executor configuration](local-executor.md#host-setup).

Use `--executor platform` to start sessions through agent-manager and follow
their turns over A2A. The runner host supplies the organization, private state
directory and one profile per advertised harness, subscription and provider.
For example, add this block to the runner configuration.

```yaml
executorConfig:
  organization: example
  stateDir: /var/lib/beekeeper/platform
  profiles:
    - harness: codex
      subscription: codex-work
      provider: openai
      agent: builder
  agentManager:
    url: https://agent-manager.example.org/mcp
    tokenFile: /run/beekeeper/agent-manager.token
  a2a:
    url: https://a2a.example.org:443
    tokenFile: /run/beekeeper/a2a.token
```

Each service uses TLS with the system trust store. Supply a host token for
each service's audience. The runner reads its file on each request or RPC, so
the host can rotate tokens while the runner is active. The state directory and
service token paths must be absolute. For both the local and platform executors, a `bk1.`
bundle arrives with the offer. The top-level `contextFiles` map resolves host
references.

## Git access

`git.access` sets the git power the runner lends its sessions. It is `none`
unless the host sets it. Any value other than `none`, `read` or `write` is a
configuration error.

```yaml
git:
  access: read
```

- `none`: sessions get no git at all: no checkout, fetch, push or git
  credential.
- `read`: sessions fetch with the host's git login and cannot push.
- `write`: sessions fetch and push with the host's git login.

The local executor enforces the level in its host proxy. See
[what a session can access](local-executor.md#what-a-session-can-access).

Under `none`, the platform executor starts each session with agent-manager's
`noWorkspace`, so the session has no workspace or repository. You can omit
`executorConfig.workspaceManager` and each profile's `workspace`, as in the
example above. If you supply workspace-manager settings, the runner logs once
that it is ignoring them. It never connects to workspace-manager in this mode.

Under `write`, set each profile's `workspace` and configure
`executorConfig.workspaceManager.url` and `tokenFile`. The runner connects on
the first turn that needs a grant. It calls `authorize_workspace` for the
profile's workspace and passes the grant to `start_session`.

The Agent Platform's workspace-manager accepts callers only through muster.
The executor calls workspace-manager directly, so `write` requires an endpoint
that accepts the runner host's credentials. Support for the platform's muster
authentication path is open. Before enabling `write`, also check whether
cluster egress injects a git credential into sessions on the granted workspace.

The platform executor refuses `read` at startup because a workspace grant
cannot be narrowed to read-only.

## Publish host observations

The host publishes a snapshot to `readingsFile` at startup and replaces it
atomically as pressure or provider readings change. For example, a host with
one subscription could publish the following snapshot. Use the provider's actual
observation and reset times for a live reading.

```yaml
pressure:
  load: 0.3
  freeMemory: 8Gi
  freeDisk: 90Gi
  gitHubRemaining: 4000
  busy: false
usage:
  - subscription: codex-work
    weekly: 10
    shortWindow: 5
    weeklyResetsAt: "2026-11-30T12:00:00Z"
    observedAt: "2026-11-27T10:00:00Z"
```

`pressure` is required. Load is the one-minute load average per CPU. Set
`busy: true` to decline new work. `usage` is optional and names the subscriptions
advertised at registration. Publish only observed values. The runner watches
the directory for file replacement, posts changed pressure to `/runner/v1/status`
and sends each newer subscription reading to `/runner/v1/usage`. Replacing
`tokenFile` refreshes the coordinator's copy of a local runner's host token
even while the runner is idle.

## Sessions and reconnects

If the coordinator refuses the runner with `token_invalid`, `token_expired` or
`not_registered`, the runner stays up and logs one warning with the reason and
the `tokenFile` path. It retries with exponential backoff up to one minute.
Renew the token in that file to trigger an immediate reconnect; a
registration is picked up by the next retry. The runner receives no offers
while it is refused. Running sessions keep retrying their reports and stop
only when their lease runs out without one accepted. Any other refusal, such
as `runner_mismatch`, stops the runner.

The process holds one offer stream. After the coordinator acknowledges an
acceptance with a session, the runner starts its executor. The executor reports
progress and the terminal outcome. The runner sends heartbeats every third of
the advertised lease, including while the executor starts. A stream reconnect
preserves running sessions. On a process restart, the runner checks its
executor's recorded tasks against the coordinator on the first connection.
Restart the platform runner with the same identity and state directory before
the heartbeat lease expires to resume its turns and report their outcomes.
After a later restart it cancels the turn of each task the coordinator no
longer places on it and removes the task's record once the turn has ended or
kagent no longer knows it. A start whose reply was lost names no turn to
cancel; its record is kept only to replay the start for a new offer of the
same task.
Local and fake sessions end with the runner process. Their tasks become
`Lost` when the lease expires, or `Canceled` if cancellation was requested.

The command's executor registry constructs the selected executor on the host.
When wiring a local or platform executor, its factory supplies clients authenticated
as that host with the credentials for each target service. The runner's
`tokenFile` authenticates only requests to the coordinator.
