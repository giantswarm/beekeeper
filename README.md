# beekeeper

beekeeper is being rebuilt as a new major version. The previous implementation has been
removed from this repository; its releases remain on
[GitHub Releases](https://github.com/giantswarm/beekeeper/releases).

The new version is landing in parts:

- `beekeeper serve --config <file>`, the server: the coordinator, elected by a Lease, that
  places agent tasks on runners and keeps their heartbeat leases, with [MCP tools](docs/mcp-tools.md) and the runner API
  ([docs/runner-api.md](docs/runner-api.md), [docs/configuration.md](docs/configuration.md),
  [docs/operations.md](docs/operations.md)).
- `beekeeper runner --config <file> --executor fake` connects a registered host, runs
  fake sessions and reports pressure, usage and heartbeats ([docs/runner.md](docs/runner.md)).
  `beekeeper runner login` logs the host in, and `beekeeper runner register` binds a cluster
  runner to its ServiceAccount.
- `api/v1alpha1`, Beekeeper's resources: runners, agent tasks, agent sessions and
  subscriptions ([docs/api.md](docs/api.md)), with their generated CustomResourceDefinitions in
  `config/crd`.
- `internal/placement`, `internal/pace` and `internal/focus`, the pure functions that decide which
  runner takes a task and when a subscription may start a session ([docs/placement.md](docs/placement.md)).
- The [Helm chart](helm/beekeeper) installs the CRDs and runs the server with a leader and
  a standby. See [installation and upgrades](docs/operations.md#installing-the-chart).
- The generated build, test and release pipeline (CircleCI and GitHub Actions).

## Development

```bash
make build   # the binary for this machine
make test    # Go tests and the chart's unit tests
make generate  # deepcopy functions and CustomResourceDefinitions from api/
pre-commit run --all-files
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for commit and pull request conventions.
