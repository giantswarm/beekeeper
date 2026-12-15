# Local executor

An accepting runner calls `local.New` once and `Start` for each accepted offer. Pass the session lifetime context to `Start`. Its callback receives progress changes and one terminal report. The runner owns heartbeats, placement decisions and transcript upload.

## Host setup

Use a local Linux Docker Engine with read-only image mounts (tested with Engine 29.10). Run one runner OS account per organization, with its own private session directory, git credential helper (used under `read` and `write` [git access](runner.md#git-access) by profiles without a [workspace](#git-through-a-workspace)), public git author identity and provider subscriptions.

Select the executor with `beekeeper runner --config runner.yaml --executor local`.
Add the following fields to the [runner configuration](runner.md). Set an
absolute session directory and point the model origin at the host's authenticated
provider gateway. Use the profile names advertised when registering the runner.

```yaml
executorConfig:
  directory: /var/lib/beekeeper/sessions
  gitName: Example Host
  gitEmail: host@example.org
  profiles:
    - harness: codex
      subscription: codex-work
      provider: openai
      model: gpt-5
      origin: http://127.0.0.1:8080
contextFiles:
  implementation-brief: bundles/implementation.json
```

The optional `contextFiles` map binds host references to JSON files. A `bk1.`
bundle arrives in the offer. Relative paths are resolved from the runner configuration.

A profile selects the exact `(harness, subscription, provider)` advertised by the runner. Supply its model ID and model API origin. An authenticated gateway on the host's loopback address can back the origin. A profile can also supply an authenticating HTTP transport for a remote HTTPS endpoint. Codex speaks the Responses API. Claude Code and OMP speak the Messages API.

The defaults in [docker.go](../internal/executor/local/docker.go) pin Claude, Codex and OMP to the platform harnesses from release 1.33.2 and the network toolchain to 0.1.0. Pre-pull the configured references with `docker pull <image>@sha256:<digest>`. To track an installation's versions, set the profile's image and named toolchain references to the digests from that installation. Docker mounts each toolchain read-only at `/opt/kagent/tools/<name>` and appends its `bin` directory to PATH. Agy needs a platform image before it can be advertised here.

The platform publishes the harness references and toolchain layout in [agent-toolchains](https://github.com/giantswarm/agent-toolchains).

## What a session can access

Each container runs as UID 65532 with an empty home, a temporary writable workspace, a read-only root filesystem and no external network interface. Its input is a read-only task file. Its only connection to the host is a session-specific Unix socket. A loopback relay from the network toolchain makes that socket reachable by ordinary git and model clients.

The host proxy forwards model requests to the selected subscription. What it serves for git depends on the runner's [git access](runner.md#git-access):

| `git.access` | Checkout | Discovery and fetch (`git-upload-pack`) | Push (`git-receive-pack`) |
|---|---|---|---|
| `none` (default) | None | Refused with HTTP 403 | Refused with HTTP 403 |
| `read` | The offered repository | Forwarded with the host's git login | Refused with HTTP 403 |
| `write` | The offered repository | Forwarded with the host's git login | Forwarded with the host's git login |

Under `none` the session has no git: the container gets no checkout and no git remote at the host, the proxy refuses every git request and never calls the credential helper. Under `read` and `write` the proxy serves smart HTTP for the offered GitHub repository only. It obtains the host's git login from the credential helper after checking the route, applies the login to the outbound request and refuses redirects. The harness can commit with the configured public author name and email; pushing needs `write`. An existing offered branch is checked out. A new branch starts at the remote default branch.

### Git through a workspace

A profile can name a workspace-manager workspace instead. Its sessions then get git the way a Session in the cluster does: with the person's own grant of the workspace's provider App, which they granted once in muster (Backstage's Connections), and not with the host's git login. Pushes and pull requests show the person, through the App.

```yaml
login:
  # ...
  audiences:
    muster: [openid, offline_access, email, groups, "audience:server:client_id:agent-platform"]
executorConfig:
  # ...
  profiles:
    - harness: claude
      subscription: claude-work
      provider: anthropic
      model: claude-opus-5-5
      origin: https://api.anthropic.com
      workspace: project
  muster:
    url: https://muster.example.org/mcp
    audience: muster
```

- `muster.url` is muster's MCP endpoint. `muster.audience` names the runner [login's audience](runner.md#tokens-for-other-services) for muster: a token for muster alone, separate from the one the runner sends Beekeeper. muster's `credentialProvider.localRunners.clients` lists the runner's client.
- `muster.authorizeTool` is workspace-manager's `authorize_workspace` as muster names it, by default `x_workspace-manager_authorize_workspace`.

Before the session starts, the runner calls `authorize_workspace` through muster as the person. Workspace-manager checks that they can read every repository of the workspace. The session starts only if the workspace is granted and the offered repository is one of its repositories. The runner then asks muster for the person's token of the provider instance the grant names for `github.com`. Each git request carries that token. It is fetched again at least every five minutes, so a grant disconnected in muster stops reaching the session within that time. The session never sees the token. When muster releases none, such as before the person granted the App, the session doesn't start; later, git shows muster's reason with HTTP 403.

The rest is the same as with the host's login: `git.access` decides fetch and push, and only the offered branch may change. A profile without a workspace keeps the host's git login.

A push may update only the offered branch. Before the host's login is read, the proxy reads the push's ref updates and refuses the whole push if any of them updates another ref, such as the default branch, a tag or another branch, or deletes the offered branch. A session offered no branch can't push at all. Creating the branch and force-pushing it are allowed. Git shows the reason for each refused ref as `[remote rejected] … (beekeeper: …)`, and nothing reaches GitHub. Signed pushes aren't supported.

Docker removes the workspace and home when the session ends. Pushed commits remain on GitHub. The runner's private session directory keeps a JSON-lines transcript of assistant text, progress and the outcome. Known credential patterns are redacted. The executor discards raw tool arguments, tool output and CLI stderr. The transcript location in each report is a host path the runner can read for upload.

## Verify locally

With the default images pulled, run the three platform CLIs against local model fixtures and a disposable git repository.

```sh
BEEKEEPER_LOCAL_DOCKER_TEST=1 go test -race -count=1 ./internal/executor/local
```

The Codex scenario runs with `write` access. It executes a shell tool, checks the host filesystem and environment boundary, clones a repository, commits and pushes a branch, and returns a structured result. Its cancellation case stops a session between tool calls and reads the retained transcript. Claude and OMP each complete a Messages turn and return their structured result. These tests use synthetic credentials.
