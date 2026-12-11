# The runner API

A runner is a process on a laptop, a build machine or in a cluster that runs
an organization's agent sessions. It speaks to Beekeeper over HTTP and JSON
under `/runner/v1`. The Go wire types are in
[`pkg/runnerapi`](../pkg/runnerapi), so a runner client imports them.

An idle runner is one process blocked reading its stream: Beekeeper sends it
nothing but a ping every 25 seconds until there is work.

## Who calls

Every request carries one bearer, `Authorization: Bearer <token>`. The
organization never comes from the token or the network: the configuration
maps it to its namespace.

| Caller | Bearer | Endpoints |
|---|---|---|
| A member of an organization | their own ID token | `POST /register` and `POST /deregister`, for their own runners |
| A local runner | its host's own ID token | every endpoint, as its host |
| A cluster runner | its projected ServiceAccount token | `POST /register` to update its offer, `POST /deregister` for itself, and every other endpoint |

Beekeeper routes a bearer by its `iss`, before it verifies it:

- A token of the configured issuer (`oidc.issuerURL`) must verify as a
  member's does: signed by a key from the issuer's JWKS, `aud` containing
  Beekeeper's client ID (`oidc.audience`), and unexpired. It must be a
  person's: an organization's principal (the identity its workflows offer
  tasks as) never starts a session and has no runner endpoint.
- Any other token is a ServiceAccount's. A TokenReview with
  `spec.audiences: [<oidc.audience>]` must authenticate it as
  `system:serviceaccount:<namespace>:<name>` for that audience. Beekeeper
  keeps a review that succeeded for at most a minute, and never past the
  token's `exp`, so a deleted ServiceAccount or Pod is refused within a
  minute.

On every endpoint but `POST /register` and `POST /deregister`, whose bodies
name the runner, the runner names itself in the header
`Beekeeper-Runner: <organization>/<name>`. The bearer must be that Runner's
own:

- A runner without `spec.serviceAccount` authenticates as its host: the
  token's username is the Runner's `spec.host`.
- A runner with `spec.serviceAccount` authenticates as that ServiceAccount,
  in the organization's namespace, and only as it. Its host's own token is
  refused.

Terms:

- A **member** is a person whose token maps to a Kubernetes username and
  groups (`oidc.usernameClaim`, `oidc.groupsClaim` and their prefixes, as
  the kube-apiserver maps them) and whom a SubjectAccessReview allows
  `hostAccess` in the organization's namespace. Registering makes them the
  runner's **host**: its sessions run as them, and push as them where the
  runner's [git access](runner.md#git-access) allows it.
- A **local runner is the person.** Anything that holds the host's
  Beekeeper-audience ID token can act as any of their runners without a
  ServiceAccount. Keep the token file readable only by the host.
- The **host check** runs when the runner connects, before every offer,
  and when an offer is accepted, and records its result in the runner's
  `status.hostAccess`, so a connected runner's status says whether its host
  may take work, also while it has no slots. A
  runner whose host the SubjectAccessReview refuses gets no offer, but
  keeps reporting its sessions.
  - For a local runner, Beekeeper keeps the newest host token the runner
    presented. The kept token must be unexpired, and a SubjectAccessReview
    of its username and groups must allow the host. A newer token for a
    refused host checks the host again at once. A local runner whose host
    token expired is refused on every endpoint, its session reports
    included, until it presents a new one.
  - A cluster runner holds no person's token, and Beekeeper keeps none for
    it. Its host check is the SubjectAccessReview of `spec.host` and
    `spec.hostGroups`: the host's identity as of their last registration
    of the runner. Beekeeper checks a refused host again every minute, and
    at once when the host registers the runner again.
- A cluster runner's sessions run as its host too. Sessions that act as
  the host from a cluster need a delegation of the host's identity from the
  identity provider, an RFC 8693 token exchange, which Beekeeper does not
  do. Until then the platform executor takes its service tokens from files,
  as it does for a local runner ([Run a Beekeeper runner](runner.md)).

## Endpoints

| Endpoint | Body | Answer |
|---|---|---|
| `POST /register` | `{organization, name, kind, slots, focus, purposes[], harnesses[{name, subscription, provider}], capabilities[], limits, serviceAccount}` | `201 {runner, created: true}`, or `200 {runner, created: false}` for an update |
| `POST /deregister` | `{organization, runner}` | `200 {}` |
| `GET /stream` | | `200`, `application/x-ndjson`: one message per line |
| `POST /answer` | `{task, accept, reason, model}` | `200 {session}` |
| `POST /status` | `{pressure: {load, freeMemory, freeDisk, gitHubRemaining, busy, observedAt}}` | `204` |
| `POST /session` | `{task, phase, progress, result, reason, transcript}` | `204` |
| `POST /usage` | `{subscription, weekly, shortWindow, weeklyResetsAt, shortWindowResetsAt, observedAt}` | `200 {kept}` |

### Register and deregister

Registering creates a runner or updates the registered one. A runner with an
`offer` registers it when it starts, and `beekeeper runner register` and
`beekeeper runner deregister` send these requests with the host's login
([Run a Beekeeper runner](runner.md#register-and-deregister)).

- The installation comes from the configuration, the host from the token.
  The name is a DNS label, `kind` is `local` (the default), `cluster` or
  `responder`, and `focus` must parse ([Focus](placement.md#focus)).
- A harness's Subscription that doesn't exist yet is created with the
  harness's `provider`, which it then needs. An existing one, also one
  declared outside Beekeeper, must be of the harness's `provider`, if it
  names one: another provider is a `409`. Harnesses that name the same
  Subscription name the same `provider`, or none: two are a `400`.
- A member creates or updates their own runner. Another host's runner of
  the same name is a `409`. The member's registration replaces the whole
  spec, except the offer of a runner bound to a ServiceAccount.
- `serviceAccount` binds a runner of kind `cluster` to a ServiceAccount, a
  DNS subdomain, in the organization's namespace. A ServiceAccount is bound
  to at most one Runner per namespace: a second is a `409`. Binding it
  records the member's groups, from their token, as `spec.hostGroups`.
  Binding the runner to another ServiceAccount, or none, closes its stream.
- A cluster runner's ServiceAccount updates only the offer of the Runner
  bound to it: `slots`, `focus`, `purposes`, `harnesses`, `capabilities` and
  `limits`. It cannot create a runner, nor change its host, kind or
  ServiceAccount. A ServiceAccount no runner of that name is bound to is a
  `403` with reason `not_registered`.
- That offer is the runner's. A member who updates a Runner bound to a
  ServiceAccount changes its `kind` and `serviceAccount` and records their
  groups again; the Runner keeps its offer, and no Subscription of the
  member's harnesses is created. A member's offer applies to a cluster
  runner only when they create it.
- Deregistering deletes the Runner and closes its stream. Its offered tasks
  go back to `Queued`; its started ones end `Lost` with `runner
  deregistered`. Its host may deregister it with their own token, if they
  are still a member, and a cluster runner may deregister itself.

### The stream

The first message is the hello:

```json
{"type":"hello","runner":"laptop","heartbeatInterval":"10s","lease":"30s"}
```

Then, as they happen:

| Message | Meaning |
|---|---|
| `{"type":"offer","offer":{task, kind, class, subject, repo, branch, harness, subscription, provider, context, inputs, deadline}}` | A task for the runner, on that harness and subscription. Answer it within the offer-answer lease. |
| `{"type":"cancel","task":…,"reason":…}` | Stop the task's session and report it `Canceled`. |
| `{"type":"withdraw","task":…}` | The offer is no longer the runner's to answer. |
| `{"type":"ping"}` | Every 25 seconds, to keep the connection open. |

- An open stream is the runner's `status.connected`. A runner without one
  gets no offer.
- A new stream replaces the runner's old one, which ends.
- Beekeeper ends a stream cleanly within half an hour (27 to 30 minutes,
  spread so runners don't reconnect together), before a proxy's limit on a
  request's duration can reset it, and when its leadership moves. The runner
  then opens a new one.
- On connecting, Beekeeper checks host access again before sending any
  unanswered offer. The runner gets its eligible offers and unconfirmed
  cancels again, so a runner that reconnects, to the same Beekeeper or to a
  new leader, misses nothing.

### Answers

- Accepting checks host access again. If access has lapsed, the task returns
  to the queue. Otherwise Beekeeper starts it (`Started`) and records its session, named
  `<task>-<n>` for its n-th placement.
- Declining puts the task back to `Queued` with the decline recorded. The
  runner isn't offered that task again within the decline backoff, so it
  goes to another runner.
- No answer within `leases.offerAnswer` counts as a decline: `no answer
  within 30s`, and the runner gets a `withdraw`.
- Answering a task that isn't offered to the runner is a `409`.

### Session reports

- Each report is the session's heartbeat. A runner sends one per started
  session at least every `heartbeatInterval`, a third of the lease.
- After a runner restart, the same runner can resume reporting a `Started`
  or `Running` task before its heartbeat lease expires. The platform executor
  recovers turns from its state directory. Local sessions end on process exit.
  The stream only replays unanswered offers and unconfirmed cancels.
- The first `Running` report makes the task `Running`. `Succeeded`, `Failed`
  and `Canceled` end it with the report's result and reason.
- A `Failed` within `leases.placementFailure` of the session's start is a
  placement failure: the task goes back to `Queued` and is placed again,
  up to three sessions in all. The third one's failure ends it `Failed`.
- A started task without a heartbeat for `leases.heartbeat` ends `Lost`, or
  `Canceled` if its cancel was requested.
- Progress is written at most every 30 seconds; the task source shows the
  latest at once.
- A report for a task that has no started session on the runner is a `409`.

### Usage

A runner reports a reading only for its own harnesses' subscriptions (else
`403`). Beekeeper keeps the newest reading of any runner: an older one is
ignored and answered `{"kept": false}`.

## Errors

Errors are `application/problem+json` (RFC 9457) with a `detail`. A `403`
has a `reason`. A runner acts on these:

| Reason | When | The runner |
|---|---|---|
| `token_invalid` | The bearer doesn't verify, isn't for Beekeeper's audience, or isn't a person's or a ServiceAccount's. | waits for a new token and tries again |
| `token_expired` | A person's token is past its expiry. | waits for a new token and tries again |
| `not_registered` | No runner of that name is registered in the organization, or none is bound to the ServiceAccount. | waits for its registration and tries again |
| `runner_mismatch` | The bearer is another person's or another ServiceAccount's, or the host's own for a runner bound to a ServiceAccount. | stops |

A refused stream gets no hello and no offer.

| Status | When |
|---|---|
| `400` | An invalid body or registration, or no `Beekeeper-Runner` header. |
| `403` | Every refusal: no or a wrong credential, a person who isn't a member, a runner acting on another's. Each is counted in `beekeeper_refusals_total{endpoint,reason}` and logged as `[AUDIT]`. |
| `404` | An unknown organization or runner to deregister. |
| `409` | A task that isn't offered to, or started on, the runner; a runner name that is another host's; a ServiceAccount bound to another runner. |
| `503` | This replica isn't the leader, or the token issuer or the Kubernetes API didn't answer. It has a `Retry-After`. |

A runner of one organization never sees or reaches another organization's
task: offers go only to runners of the task's namespace, and every task a
runner names is looked up in its own namespace.
