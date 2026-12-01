# Placement and subscription pace

Placement decides which queued agent task goes to which runner. It is a pure
function, `placement.Place(input, policy) → decisions`, in
[`internal/placement`](../internal/placement). It takes the tasks, runners,
recent sessions, subscriptions and the clock as values, and does no I/O.
Beekeeper runs it whenever one of its inputs changes. The `capacity` tool asks
it about a hypothetical starting task, so a queue's gate and a placement can't
disagree.

## Order

Queued tasks are placed one at a time, in this order:

1. class: `incident`, `repair`, `continuing`, `starting`;
2. the task's priority, lower first, with an unset priority last;
3. age, older first;
4. name, so equal tasks are placed deterministically.

Each offer takes its slot and its subscription headroom before the next task
is placed.

## Matching

A runner can take a task only when every check below passes, checked in this
order:

| Gate | The runner… |
|---|---|
| `offline` | is connected. |
| `host` | has a host whose latest access check, before an offer, allowed them to use the organization's namespace. |
| `purpose` | takes the task's kind. A responder takes incidents only. |
| `focus` | has a focus that matches the task's fields ([Focus](#focus)). |
| `capability` | has every capability the task requires. |
| `harness` | has a harness for the task, logged in to a known subscription. |
| `declined` | hasn't declined this task within the decline backoff (10 minutes). |
| `slot` | has a free slot. Offered, started and running tasks hold one. |
| `pressure` | reported pressure within its bounds: load per CPU (0.9), free memory (2 GiB), free disk (10 GiB), the host's GitHub budget (500), and not busy. A runner may set its own bounds. |
| `pace` | has a subscription on pace for the task's class ([Subscription pace](#subscription-pace)). |

Runners of other organizations are never considered and never named.

## Choice

Among the runners and subscriptions that fit, the first by:

1. **Affinity.** The task's preferred runner, and a continuing task without
   one the runner of its subject's last session. While that runner is held
   only by something that passes (offline, slot, pressure or pace), the task
   waits for it for up to five minutes from when it was queued. Then any
   matching runner takes it. A runner that can't take the task at all gets
   no wait.
2. Preferred capabilities, such as a test target's.
3. The preferred provider first, and the provider to avoid last.
4. Paced subscriptions before unpaced ones, such as API keys.
5. The subscription furthest behind its even pace.
6. The runner with the most free slots.

## Why a task waits

A task that no runner takes gets the reason of the runners that came closest:
those that failed the latest gate. The reason names the gate with its
numbers. The gate is a metric label.

| Gate | Reason |
|---|---|
| `no_runner` | `no runner is registered` |
| `offline` | `runner laptop-a is not connected`, or `no runner is connected` |
| `host` | `no runner's host may take work: laptop-a: <why>` |
| `purpose` | `no runner takes starting implement tasks` |
| `focus` | `no runner's focus matches team:Atlas` |
| `capability` | `no runner with focus team:Bumblebee has docker and agentlab` |
| `harness` | `no runner has harness codex` |
| `declined` | `every matching runner declined: laptop-a: <its reason>` |
| `slot` | `no free slot with docker: laptop-a 2/2` when the task requires capabilities, else `no runner with focus team:Bumblebee has a free slot: laptop-a 2/2, laptop-b 1/1` |
| `pressure` | `no matching runner is within its pressure bounds: laptop-a: free disk 2.5 GiB below 10 GiB` |
| `pace` | the subscription's reason, below |
| `affinity` | `waiting up to 4m0s for runner laptop-b, the runner of the subject's last session: no free slot (1/1)` |

A queued task whose deadline has passed fails with `not started by its
deadline <time>`.

## Focus

A runner's focus is a board filter in GitHub's syntax, matched against the
fields a task carries ([`internal/focus`](../internal/focus)):

- `team:Bumblebee` holds when the field has the value; `team:A,B` when it has
  either. Values may be quoted: `kind:"Bug 🐞"`.
- `-customer:Acme` holds when the field has none of the values.
- `has:customer` and `no:customer` hold when the field has a value, or none.
- Every qualifier must hold. An empty focus matches every task.
- Field names and values ignore case. Field names also ignore dashes,
  underscores and spaces, so `parent-issue` and `parentIssue` are the same
  field.

## Subscription pace

A session starts on a subscription only while all of these hold
([`internal/pace`](../internal/pace)):

- The newest reading is no older than its stale age (30 minutes). Otherwise:
  `subscription claude-1: reading is 45m0s old, older than 30m0s`.
- Its short window is below its stop threshold (90%), for every class.
  Otherwise: `subscription claude-1: short window at 92%, stop at 90%`.
- Its weekly use is at or below even pace, the elapsed share of the week.
  Otherwise: `subscription claude-1 ahead of pace: 62% of the week used at 50%
  elapsed`. Incident, repair and continuing tasks may run ahead of even pace
  by the headroom (10%).

Use is the reading plus the headroom reserved for sessions offered since the
reading. Each offer reserves 1% of the week and 5% of the short window.
Reservations are kept in the task's status, so a new leader keeps them. A
reading taken after a reservation includes that session's use, and an older
reading never drops a newer reservation. When only the reservations push a
subscription over, the reason says so: `no new headroom on shared: 50% of the
week used and 1% reserved at 50% elapsed`. So two runners competing for the
last headroom start one task. An unpaced subscription always fits and
reserves nothing.

A subscription may set its own week length, stop threshold, headroom, stale
age and reservation. Unset rules take these defaults.
