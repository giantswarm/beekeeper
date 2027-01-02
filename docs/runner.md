# Run a Beekeeper runner

A runner is a registered runner of an organization. It authenticates as its
host, the person who registered it, or as its ServiceAccount
([who calls](runner-api.md#who-calls)).

## A local runner

A local runner runs on its host's machine and authenticates as its host. It
logs the host in at the issuer Beekeeper trusts, and registers its offer
when it starts:

```yaml
serverURL: https://beekeeper.example.org
organization: example
name: laptop
login:
  issuerURL: https://dex.example.org
  clientID: beekeeper-runner
  scopes: [openid, offline_access, email, profile, groups, "audience:server:client_id:beekeeper"]
  redirectURLs: [http://localhost:8000, http://localhost:18000]
offer:
  slots: 2
  focus: team:Example
  harnesses:
    - {name: claude, subscription: claude-work, provider: anthropic}
  capabilities: [docker]
readingsFile: readings.yaml
```

File paths are relative to the configuration file. HTTPS uses the system trust
store. A loopback server may use HTTP.

- `login.issuerURL` is Beekeeper's `oidc.issuerURL`. `login.clientID` is a
  public client of the issuer: it has no secret, and it allows the redirect
  URLs.
- The host's ID token must be for Beekeeper's audience (`oidc.audience`).
  Dex issues one for a cross-client scope,
  `audience:server:client_id:<oidc.audience>`, if Beekeeper's client lists
  the runner's client in its `trustedPeers`. Other issuers may refuse a
  scope they don't know, so the runner adds none: without `scopes`, it
  requests `openid`, `offline_access`, `email`, `profile` and `groups`.
- `login.redirectURLs` are loopback URLs with a port. The login listens on
  the first whose port is free; `localhost` listens on `127.0.0.1` and, if
  the machine has it, `::1`.
- `login.file` keeps the login, by default `login.json`. `login.caFile`
  trusts a CA for the issuer besides the system's.
- `login.audiences` names [tokens for other services](#tokens-for-other-services),
  each with its scopes.
- `offer` is the runner's registration without its organization and name:
  `kind`, `slots`, `focus`, `purposes`, `harnesses`, `capabilities` and
  `limits` ([register](runner-api.md#register-and-deregister)).

Log the host in once:

```sh
beekeeper runner login --config runner.yaml
```

The command prints a URL and opens it in a browser; with `--no-browser` it
only prints it. The host logs in at the issuer, and the issuer sends the
browser back to the command. The command keeps the host's ID token and
refresh token in `login.file`, which only the host can read, and prints no
token. It gives up after five minutes. It then refreshes the new login
once: Dex keeps a new login's upstream refresh token apart until its first
refresh, and an upstream identity provider that rotates refresh tokens,
such as Zitadel, would refuse that copy after another client of the host
refreshed.

Then run the runner, for example as a user service:

```ini
# ~/.config/systemd/user/beekeeper-runner.service
[Unit]
Description=Beekeeper runner

[Service]
ExecStart=beekeeper runner --config %h/.config/beekeeper/runner.yaml --executor local
Restart=on-failure

[Install]
WantedBy=default.target
```

```sh
systemctl --user enable --now beekeeper-runner
```

The runner registers its offer when it starts, as its host, and again after
the coordinator refuses it with `not_registered`. A runner without `offer`
doesn't register: register it another way first.

The runner's bearer is the host's ID token. The runner refreshes the login
when the token expires within five minutes. Runners that share a login file
refresh it in turn, under a lock on `<file>.lock`, since the issuer may
refuse a refresh token that was used once.

The login lasts as long as the issuer's refresh token: with Dex, its
absolute lifetime (`expiry.refreshTokens.absoluteLifetime`). Then, or when
the issuer refuses the refresh, the runner logs once that the host's login
lapsed and waits. Run `beekeeper runner login` again: the new login wakes
the runner at once. A refresh that the issuer doesn't answer, or fails on
its side, is tried again, at most once a minute, and the runner logs once
that a new login ends it if it keeps failing.

Anything that holds the login can act as the host's runners. Keep it
readable only by the host.

### Tokens for other services

The runner may call services besides Beekeeper as its host, such as muster
for the local executor's [workspaces](local-executor.md#git-through-a-workspace).
Each gets its own ID token of the same login, for its audience alone, so
neither service can replay the other's token:

```yaml
login:
  # ...
  scopes: [openid, offline_access, email, profile, groups, "audience:server:client_id:beekeeper"]
  audiences:
    muster: [openid, offline_access, email, groups, "audience:server:client_id:agent-platform"]
```

The login asks the issuer for `scopes` and every audience's scopes together.
Each refresh then asks for one set: the token the runner sends Beekeeper
names Beekeeper's audience and the runner's client, and the token for
`muster` names muster's audience and the runner's client. Dex allows a
refresh to ask for fewer scopes than its login, and issues a cross-client
audience only if that client lists the runner's client in its
`trustedPeers`. Both tokens live in `login.file`, refreshed under the same
lock. Adding an audience needs a new login: the issuer refuses a refresh
for scopes its login didn't have, and the runner says so.

A local runner can also read its host's ID token from a file: set
`tokenFile` in place of `login`. Replace the file, atomically, before the
token expires. The runner reads it on every request and wakes when it
changes.

## A cluster runner

A cluster runner runs in a cluster and authenticates as its ServiceAccount.
Its host binds it once, with their own login, as `kind: cluster` bound to a
ServiceAccount in the organization's namespace:

```sh
beekeeper runner register --config runner.yaml --name builder --service-account beekeeper-runner
```

`runner.yaml` is the host's own configuration, with its `login`. The command
registers the runner `builder` of that organization. The runner registers
its own offer when it starts, and keeps it when its host binds it again.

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

Its configuration reads that token and carries the offer:

```yaml
serverURL: https://beekeeper.example.org
organization: example
name: builder
tokenFile: /var/run/secrets/beekeeper/token
offer:
  kind: cluster
  slots: 4
  capabilities: [docker]
readingsFile: /var/lib/beekeeper/readings.yaml
```

The runner reaches Beekeeper at the same `serverURL` as other runners. Until
its host binds it, its registration is refused with `not_registered`, and it
waits and tries again. As its ServiceAccount, it may update only its own
offer, and deregister itself.

A cluster runner holds no person's token. Its host check uses the host's
identity as of their last registration of the runner, so the host registers
it again after their groups change. A refused host is checked again every
minute.

## Register and deregister

```sh
beekeeper runner register --config runner.yaml [--name <name>] [--kind <kind>] [--service-account <name>]
beekeeper runner deregister --config runner.yaml [--name <name>]
```

Both use the configuration's credential, normally the host's login, and the
configuration's organization. `register` sends the configuration's name and
offer; `--name` and `--kind` replace them, and `--service-account` binds a
cluster runner without an offer. `deregister` deregisters the
configuration's runner, or `--name`. Each prints one line, `registered`,
`updated` or `deregistered`, or exits non-zero with the coordinator's
reason. A running runner with an offer registers itself again: stop it
before you deregister it.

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
- `write`: sessions fetch and push with the host's git login, to their
  offered branch only.

A local profile with a [workspace](local-executor.md#git-through-a-workspace)
uses the person's grant, released by muster, in place of the host's git login.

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
`tokenFile`, or a refreshed login, refreshes the coordinator's copy of a
local runner's host token even while the runner is idle.

## Sessions and reconnects

If the coordinator refuses the runner with `token_invalid`, `token_expired` or
`not_registered`, the runner stays up and logs one warning with the reason and
the `tokenFile` or `loginFile` path. It retries with exponential backoff up to
one minute. Renew the token in that file, or log in again, to trigger an
immediate reconnect; a registration is picked up by the next retry. The runner receives no offers
while it is refused. Running sessions keep retrying their reports and stop
only when their lease runs out without one accepted. Any other refusal, such
as `runner_mismatch`, stops the runner.

The process holds one offer stream. After the coordinator acknowledges an
acceptance with a session, the runner starts its executor. The executor reports
progress and the terminal outcome. The runner sends heartbeats every third of
the advertised lease, including while the executor starts. A stream reconnect
preserves running sessions. Beekeeper ends each stream cleanly within half an
hour, before a proxy's limit on a request's duration (Cilium's L7 proxy: an
hour by default) can reset it, and the runner logs that reconnect at INFO.
Only a stream lost any other way logs a warning. On a process restart, the runner checks its
executor's recorded tasks against the coordinator on the first connection.
Restart the platform runner with the same identity and state directory before
the heartbeat lease expires to resume its turns and report their outcomes.
After a later restart it cancels the turn of each task the coordinator no
longer places on it and removes the task's record once the turn has ended or
kagent no longer knows it. A start whose reply was lost names no turn to
cancel; its record is kept only to replay the start for a new offer of the
same task.
A platform session that can no longer follow its turn, for example because
the A2A edge refuses the subscription, cancels the turn before it reports
`Failed`. It stays `Running`, retrying the cancel with backoff, until kagent
reports the turn settled or no longer knows it, so a task never ends while
its turn still runs. A turn that finished meanwhile reports its own outcome.
Local and fake sessions end with the runner process. Their tasks become
`Lost` when the lease expires, or `Canceled` if cancellation was requested.

The command's executor registry constructs the selected executor on the host.
When wiring a local or platform executor, its factory supplies clients authenticated
as that host with the credentials for each target service. The runner's
`tokenFile` or `login` authenticates only requests to the coordinator.
