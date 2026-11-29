# Operating Beekeeper

`beekeeper serve --config <file>` runs Beekeeper's server
([configuration](configuration.md)). It may run as several replicas: a Lease
elects one leader, the **coordinator**, which holds the live state of every
runner, task and session. Only the leader is ready, so the Service routes
runner API and MCP requests there. To connect a host, see [Run a Beekeeper runner](runner.md).

## Installing the chart

Install one release per installation. Create the organization namespaces first.
Set `config.installation`, `config.oidc.issuerURL`, and the complete list of
`config.organizations` in your values file. Each principal is the organization's
Dex client ID. The chart defaults use an example organization and a reserved
issuer domain. See the [two-organization values file](../helm/beekeeper/tests/values/two-organizations.yaml)
for an example. Set `oidcCABundle` to the public PEM bundle if the issuer uses a private CA.

The chart grants the coordinator Beekeeper's resources through a ClusterRole,
not through RoleBindings in the organization namespaces: an agent platform
refuses a RoleBinding there for another namespace's ServiceAccount. The
coordinator reads and writes only the configured organization namespaces.

```sh
helm upgrade --install beekeeper ./helm/beekeeper --namespace beekeeper --create-namespace -f values.yaml
kubectl -n beekeeper get endpointslices -l kubernetes.io/service-name=beekeeper
```

Both pods run the server. Only the elected, initialized leader answers
`/readyz` successfully and receives Service traffic. A healthy Deployment
therefore shows **1/2 ready**. Check the Service's `/readyz` after install or
upgrade. Avoid waiting for all Deployment replicas (`kubectl rollout status`
or Helm's workload wait). For Flux HelmReleases, set `spec.install.disableWait`
and `spec.upgrade.disableWait` to `true` when using this chart.

Configuration changes restart the pods. Upgrades use `Recreate` so the old
leader releases its Lease before its replacement starts. The API is briefly
unavailable during that handover.

Helm installs the CRDs from the chart's `crds/` directory on initial install
and keeps them on uninstall. Before upgrading an existing release, apply
the new version's CRDs (or configure the Helm controller's CRD upgrade policy).
For example, from the target version's checkout:

```sh
kubectl apply -f config/crd/
```

## Listeners

| Address | Paths |
|---|---|
| `listen.api` (`:8080`) | `/mcp` ([MCP tools](mcp-tools.md)), `/runner/v1/…` ([the runner API](runner-api.md)), `/healthz` (200 while the process runs), `/readyz` (200 only on the leader, after it loaded its state) |
| `listen.metrics` (`:9090`) | `/metrics` |

## Leader election

- The Lease is `leaderElection.name` in `leaderElection.namespace`, by
  default `beekeeper` in Beekeeper's own namespace, with controller-runtime's
  defaults: a 15 s lease, renewed every 2 s.
- After 10 s without a successful Lease renewal, the replica becomes unready,
  stops serving coordinator requests and refuses coordinator writes.
- A newly elected leader reads every Runner, AgentTask, AgentSession and
  Subscription of the organizations' namespaces from the API, and marks
  every runner disconnected: runners reconnect to it.
  - Each started task's heartbeat lease and each offer's answer window start
    at that moment, so runners have a lease to reconnect in.
  - Reservations of subscription headroom are in the tasks' status, so they
    hold across leaders.
- A leader that loses its Lease exits, and starts again as a candidate.

## How the coordinator works

- It is the only writer of task, session and runner status. It writes only
  on change: a phase or reason changed, a runner connected, and a session's
  progress at most every 30 s. Heartbeats stay in memory.
- It is event-driven. Every input change (an offered or canceled task, a
  registration, a stream opened or closed, an answer, a report) runs
  placement and acts on it at once: it checks the host, persists the offer,
  then sends it on the runner's stream.
- One timer wakes it at the next instant a decision can change: an offer's
  answer window, a heartbeat lease, the end of an affinity wait or a decline
  backoff, a deadline, a reading going stale or a usage window starting
  again, a host token expiring, a retried check, or retention. Nothing polls.
  An idle coordinator does no work, and an idle stream only pings every
  25 s.
- A write that fails is retried 5 s later. A resource deleted outside
  Beekeeper is forgotten.
- Ended tasks are deleted after `retention.tasks` (7 days) and ended
  sessions after `retention.sessions` (30 days).

## Permissions

Beekeeper's ServiceAccount needs:

- in each organization's namespace, `get`, `list`, `watch`, `create`,
  `update`, `patch` and `delete` on `runners`, `agenttasks`,
  `agentsessions` and `subscriptions` of `beekeeper.giantswarm.io`, and
  `get`, `update` and `patch` on their `/status`;
- `create` on `subjectaccessreviews` of `authorization.k8s.io`;
- in its own namespace, `create` on `leases` of `coordination.k8s.io`,
  `get` and `update` on the release's Lease, and `create` and `patch` on core
  Events to record leader elections.

## Metrics

| Metric | What |
|---|---|
| `beekeeper_offers_total{organization,outcome}` | Offers by outcome: `offered`, `accepted`, `declined`, `unanswered`, `withdrawn`. |
| `beekeeper_holds{organization,gate}` | Queued tasks by the gate that holds them ([gates](placement.md#why-a-task-waits)). |
| `beekeeper_refusals_total{endpoint,reason}` | Refused calls, by runner API path or tool name, and reason. |
| `beekeeper_time_to_place_seconds` | From a task's queueing to its offer. |
| `beekeeper_runner_slots{organization,runner,state}` | Slots `used` and `total`. |
| `beekeeper_tasks{organization,phase}` | Tasks by phase. |

Two invariants must stay 0; alert when they don't:

- `beekeeper_invariant_sessions_without_fresh_heartbeat`: started or running
  tasks whose last heartbeat is older than the lease. The lease timer ends
  them, so a non-zero value means it didn't fire.
- `beekeeper_invariant_tasks_not_offered_in_time`: queued tasks that
  placement would offer, but that weren't offered for longer than the
  offer-answer lease, across scrapes. The coordinator offers on every input
  change and timer, so a non-zero value means it missed one.

The gauges and invariants are computed on each scrape from the leader's
live state; other replicas report none. The metrics listener also serves
Go, process, client-go and leader-election metrics.

## Logs

Logs are JSON in a pod and text elsewhere, or OTLP when the standard
`OTEL_*` variables configure it. Every refusal, registration, deregistration,
offered task and cancel is logged with `[AUDIT]`, its action, outcome and
subject.
