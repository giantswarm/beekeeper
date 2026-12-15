# Beekeeper's API

Beekeeper keeps an organization's agents working. A muster Workflow offers an
agent task ("implement issue X in repo Y with this context"), and Beekeeper
places it on a runner of the same organization that may and can run it, keeps
its session alive and reports how it went. Beekeeper knows nothing about pull
requests or boards.

Its state is four custom resources in the group `beekeeper.giantswarm.io`,
version `v1alpha1`. Each lives in its organization's namespace. Beekeeper
writes them; people and workflows reach them through Beekeeper's tools, which
check who calls. The Go types are in [`api/v1alpha1`](../api/v1alpha1), and the
generated CustomResourceDefinitions in [`config/crd`](../config/crd).

## Runner

A process on a laptop, a build machine or in a cluster that runs the
organization's agent sessions. A member of the organization registers it and
becomes its **host**: sessions run and push as the host. An idle runner is one
process waiting on its stream to Beekeeper.

| Field | Meaning |
|---|---|
| `spec.host`, `spec.installation` | The host and the installation the runner is registered on. |
| `spec.kind` | `local`, `cluster` or `responder` (incident tasks only). |
| `spec.slots` | How many sessions it runs at once. |
| `spec.focus` | A board filter in GitHub's syntax, such as `team:Bumblebee`, matched against a task's fields. Empty matches every task. |
| `spec.purposes` | The task kinds it takes. Empty takes every kind. |
| `spec.harnesses` | The agent CLIs it can run, each logged in to a Subscription. |
| `spec.capabilities` | What it can run beyond a harness, such as `docker` or `agentlab`. |
| `spec.limits` | The pressure bounds for getting offers: load per CPU, free memory, free disk, the host's GitHub budget. |
| `spec.serviceAccount` | The ServiceAccount, in the runner's namespace, a cluster runner authenticates as. Without it, the runner authenticates as its host. A ServiceAccount is bound to at most one Runner per namespace. |
| `spec.hostGroups` | A cluster runner's host's groups when they last registered it. Its host check uses them, with `spec.host`. |
| `status.pressure` | The runner's latest report, including the host's busy flag. |
| `status.hostAccess` | Beekeeper's latest check, before an offer, that the host may still use the organization's namespace. |

## AgentTask

A piece of agent work a workflow offered. The workflow follows its status.

| Field | Meaning |
|---|---|
| `spec.key` | The offer's idempotency key: offering it again returns the same task. |
| `spec.kind`, `spec.class` | The work (`implement`, `review`, …) and its class: `incident`, `repair`, `continuing` or `starting`. |
| `spec.priority` | The task's priority, lower first. |
| `spec.subject`, `spec.repo`, `spec.branch` | What the task is about and where the session works. |
| `spec.fields` | The subject's board fields, matched against runners' focus. |
| `spec.requires` | Capabilities, and optionally a harness, the runner must have. |
| `spec.prefer` | A runner, a provider, a provider to avoid, and capabilities that go first among runners that fit. |
| `spec.context` | A `bk1.` reference from `context_bundle` travels with its assembled contents in the runner offer. The runner resolves other references through its host’s `contextFiles` map. |
| `spec.deadline` | The latest time a session may start. |
| `status.phase` | `Queued`, `Offered`, `Started`, `Running`, then one outcome: `Succeeded`, `Failed`, `Lost` (the heartbeat lease expired) or `Canceled`. An ended task never changes again: retries are new tasks, which the workflow decides on. |
| `status.reason` | While queued, why it waits, naming the gate with its numbers, such as `no free slot with docker`. Once failed, why. |
| `status.runner`, `status.harness`, `status.subscription`, `status.provider` | Where it runs. |
| `status.progress`, `status.result` | Turns, tool calls, pushes and tokens; then the session's summary, commits, findings and questions, and, as its task calls for them, the branch head it leaves, its verdict, a review record, the proof plan it confirmed and a bisect's culprit. |
| `status.reservation` | Subscription headroom held for the session until a newer reading includes its use. |
| `status.declines` | Each runner's latest refusal, with its reason. |

## AgentSession

One session, wherever it runs: its task and subject, the task's kind,
repository and branch, its runner, host, harness, model and subscription, its
start and end, its progress and result, and where its transcript lives. Its
liveness always comes through its runner's heartbeats. `status.verified` is
set when its runner reported its end itself, over the runner API as that
runner; a session that ended by its lease or by its runner's removal has no
record of its own and stays unverified. A session that fails within seconds
of its start counts as a placement failure: the task is placed again, and a
new session is recorded.

## Subscription

A provider account, the login inside an agent CLI. Several runners may share
one. Runners read its use through the provider's CLI and report it; Beekeeper
keeps the newest reading.

| Field | Meaning |
|---|---|
| `spec.provider` | `anthropic`, `openai`, `google`, … |
| `spec.unpaced` | An account without a weekly budget, such as an API key. |
| `spec.weekLength`, `spec.shortWindowStop`, `spec.headroom`, `spec.staleAfter`, `spec.reservePerSession` | The pace rules. Unset rules take Beekeeper's defaults. |
| `status.reading` | The weekly and short-window use in percent, when the weekly window resets, when it was read and by which runner. |

A session starts on a subscription only while its weekly use is at or below
even pace (the elapsed share of the week) and its short window is below its
stop threshold. Work that finishes something already started may run ahead of
pace by the headroom. A reading older than `staleAfter` counts as no room.

Beekeeper creates a Subscription when a runner registers a harness naming one
that doesn't exist yet. People may also declare one, such as an unpaced API
key, through GitOps or `kubectl`, and change its spec at any time; its status
is Beekeeper's. The leader watches Subscriptions, so one created, changed or
deleted outside Beekeeper takes effect at once, without a restart: the next
placement uses its spec, and runners may name it when they register. The
runners of a deleted Subscription get no task on its harness until a
registration creates it again.

## Generating

The deepcopy functions and the CustomResourceDefinitions are generated:

```bash
make generate
```
