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
therefore shows **1/2 ready**. Check the Service's EndpointSlices for one ready endpoint after
install or upgrade. Avoid waiting for all Deployment replicas (`kubectl rollout status`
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

## Network policies

The chart enables network policies for both coordinator replicas. Install Cilium
with HTTP and DNS policy enforcement before installing the chart. Use
`networkPolicy.enabled=false` when the installation supplies equivalent policies.

| Source | Destination | Allowed traffic |
|---|---|---|
| muster | Coordinator API | `/mcp` |
| Installation gateway | Coordinator API | Runner registration, deregistration, stream, answers and reports under `/runner/v1/` |
| Local kubelet | Coordinator API | `GET /healthz` and `GET /readyz` |
| Prometheus | Coordinator metrics | TCP on `service.metricsPort` |
| Coordinator | Cluster DNS | TCP and UDP lookups for the issuer hostname |
| Coordinator | Dex | HTTPS to the host and port in `config.oidc.issuerURL` (443 by default) |
| Coordinator | Kubernetes API | TCP to the API server for the operations in [Permissions](#permissions) |

Set the namespace and pod labels of each peer under `networkPolicy`. Labels
must match the pods behind the Service. Helm merges label maps, so set a
default label key to `null` when replacing it with another key. Set egress
ports to backend ports after Service translation, including `kubeAPIPort`.
The [example values](../helm/beekeeper/tests/values/two-organizations.yaml)
show this configuration.

The gateway selector identifies the proxy namespace and the owning Gateway's
name and namespace. Route external runner requests through this gateway. Terminate TLS
there and forward HTTP to the ClusterIP Service. Cilium checks the HTTP path
and the caller on the shared API port. Beekeeper authenticates the request.
An additional policy allowing TCP on that port would also admit other paths
from its selected callers. Cilium's cluster-wide localhost setting determines
whether local node traffic is exempt. With `allow-localhost=policy`, the chart
permits the kubelet's two GET probes.

By default Dex egress matches the issuer's DNS name and TLS server name. If the issuer resolves to a
Cilium-managed Service, set `networkPolicy.dexBackend.enabled=true` and
configure that backend's namespace, pod labels and target port. This replaces
the DNS-based connection rule and keeps the issuer DNS lookup. Configure
discovery and JWKS on the same issuer host.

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
  every runner disconnected: runners reconnect to it. It watches
  Subscriptions from then on.
  - Each started task's heartbeat lease and each offer's answer window start
    at that moment, so runners have a lease to reconnect in.
  - Reservations of subscription headroom are in the tasks' status, so they
    hold across leaders.
- A leader that loses its Lease exits, and starts again as a candidate.

## When a runner logs `token_invalid`, `token_expired` or `not_registered`

The coordinator refuses the runner with HTTP 403 and sends no offers. The
runner stays up, warns once and retries at intervals up to one minute.

- `token_invalid` or `token_expired` on a local runner: the host's token in
  the `tokenFile` of the warning lapsed, or the issuer retired its signing
  key while the host was offline. Write a fresh Beekeeper-audience ID token
  for the registered host to that file. The file change wakes the runner
  immediately, so it can reconnect without a restart.
- `token_invalid` on a cluster runner: the TokenReview refused its projected
  token. Check that the volume's `audience` is `oidc.audience` and that the
  ServiceAccount and Pod still exist.
- `not_registered`: no runner of the configured `organization` and `name`
  is registered, or a cluster runner's Runner is bound to another
  ServiceAccount. A runner with an `offer` registers itself again; a cluster
  runner's host binds it with `beekeeper runner register --service-account`
  ([Run a Beekeeper runner](runner.md#a-cluster-runner)).

A runner with a `login` logs "the host's login lapsed" when the issuer
refuses to refresh it, for example after the refresh token's lifetime. Its
host runs `beekeeper runner login --config <file>` again, which wakes the
runner at once.

## How the coordinator works

- It is the only writer of task, session and runner status. It writes only
  on change: a phase or reason changed, a runner connected, and a session's
  progress at most every 30 s. Heartbeats stay in memory.
- It is event-driven. Every input change (an offered or canceled task, a
  registration, a stream opened or closed, an answer, a report, a
  Subscription created, changed or deleted outside Beekeeper) runs
  placement and acts on it at once: it checks the host, persists the offer,
  then sends it on the runner's stream.
- One timer wakes it at the next instant a decision can change: an offer's
  answer window, a heartbeat lease, the end of an affinity wait or a decline
  backoff, a deadline, a reading going stale or a usage window starting
  again, a host token expiring, a retried check, a cluster runner's refused
  host to check again (every minute), or retention. Nothing polls.
  An idle coordinator does no work, and an idle stream only pings every
  25 s and is renewed within half an hour.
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
- `create` on `subjectaccessreviews` of `authorization.k8s.io`, to check
  members and hosts, and on `tokenreviews` of `authentication.k8s.io`, to
  authenticate cluster runners;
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
