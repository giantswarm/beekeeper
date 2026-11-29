# Run a Beekeeper runner

Register the runner as its host using the [runner API](runner-api.md#register-and-deregister).
Save the returned key in a file accessible only to that host. Configure the runner
with the server URL and the host's current Beekeeper-audience ID token.

```yaml
serverURL: https://beekeeper.example.org
keyFile: runner.key
hostTokenFile: host.token
readingsFile: readings.yaml
```

File paths are relative to the configuration file. HTTPS uses the system trust
store. A loopback server may use HTTP. After rotating the runner key, restart
the process with the new key.

```sh
beekeeper runner --config runner.yaml --executor fake
```

The built-in `fake` executor holds an accepted task for one second, then reports
`Succeeded` with a synthetic result. It supports cancellation. It is the default
for this release and is intended for testing placement.

Use `--executor local` to run sessions on the host's Docker Engine.
See the [local executor configuration](local-executor.md#host-setup).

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
`hostTokenFile` refreshes the coordinator's copy of the host token even while
the runner is idle.

## Sessions and reconnects

The process holds one offer stream. After the coordinator acknowledges an
acceptance with a session, the runner starts its executor. The executor reports
progress and the terminal outcome. The runner sends heartbeats every third of
the advertised lease, including while the executor starts. A stream reconnect
preserves running sessions. On a process restart, the runner checks its
executor's recorded tasks against the coordinator on the first connection.
Restart the platform runner with the same identity and state directory before
the heartbeat lease expires to resume its turns and report their outcomes.
Local and fake sessions end with the runner process. Their tasks become
`Lost` when the lease expires, or `Canceled` if cancellation was requested.

The command's executor registry constructs the selected executor on the host.
When wiring a local or platform executor, its factory supplies clients authenticated
as that host with the credentials for each target service. The Beekeeper runner
key authenticates only requests to the coordinator.
