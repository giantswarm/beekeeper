# The runner API

A runner is a process on a laptop, a build machine or in a cluster that runs
an organization's agent sessions. It speaks to Beekeeper over HTTP and JSON
under `/runner/v1`. The Go wire types are in
[`pkg/runnerapi`](../pkg/runnerapi), so a runner client imports them.

An idle runner is one process blocked reading its stream: Beekeeper sends it
nothing but a ping every 25 seconds until there is work.

## Who calls

Every token is a JWT from the configured issuer (`oidc.issuerURL`) whose
`aud` contains Beekeeper's client ID (`oidc.audience`), signed by a key from
the issuer's JWKS. The organization never comes from an argument, a header
or the network: it comes from the configuration.

| Caller | Credentials | Endpoints |
|---|---|---|
| A member of an organization | `Authorization: Bearer <their own ID token>`, unexpired | `POST /register`, `POST /deregister` (their own runners) |
| A runner | `Authorization: Bearer <runner key>` and `X-Beekeeper-Host-Token: <the host's ID token>` on every request | every other endpoint, and `POST /deregister` for itself |

- A **member** is a person whose token maps to a Kubernetes username and
  groups (`oidc.usernameClaim`, `oidc.groupsClaim` and their prefixes, as
  the kube-apiserver maps them) and whom a SubjectAccessReview allows
  `hostAccess` in the organization's namespace. Registering makes them the
  runner's **host**: its sessions run as them, and push as them where the
  runner's [git access](runner.md#git-access) allows it.
- A **runner key** is 32 random bytes in unpadded base64url, shown once at
  registration. Beekeeper stores only its SHA-256 (`spec.keyHash`).
- The **host token** must verify as a person whose username is the runner's
  `spec.host`. Beekeeper keeps the newest one per runner. An expired host
  token still identifies the host, so a runner whose host's login lapsed
  keeps reporting its sessions, but it gets no offer: before every offer
  Beekeeper checks that the kept token is unexpired and that a
  SubjectAccessReview still allows the host, and records the result in the
  runner's `status.hostAccess`. A newer token for a refused host checks the
  host again at once.
- An organization's principal (the identity its workflows offer tasks as) never
  starts a session and has no runner endpoint.

## Endpoints

| Endpoint | Body | Answer |
|---|---|---|
| `POST /register` | `{organization, name, kind, slots, focus, purposes[], harnesses[{name, subscription, provider}], capabilities[], limits, replace}` | `201 {runner, key}` |
| `POST /deregister` | `{organization, runner}` | `200 {}` |
| `GET /stream` | | `200`, `application/x-ndjson`: one message per line |
| `POST /answer` | `{task, accept, reason, model}` | `200 {session}` |
| `POST /status` | `{pressure: {load, freeMemory, freeDisk, gitHubRemaining, busy, observedAt}}` | `204` |
| `POST /session` | `{task, phase, progress, result, reason, transcript}` | `204` |
| `POST /usage` | `{subscription, weekly, shortWindow, weeklyResetsAt, shortWindowResetsAt, observedAt}` | `200 {kept}` |

### Register and deregister

- The installation comes from the configuration, the host from the token.
  The name is a DNS label, `kind` is `local` (the default), `cluster` or
  `responder`, and `focus` must parse ([Focus](placement.md#focus)).
- A harness's Subscription that doesn't exist yet is created with the
  harness's `provider`, which it then needs.
- A runner of the same name is a `409`, unless its host registers it again
  with `replace: true`: that rotates its key, closes its stream and makes the
  old key fail at once.
- Deregistering deletes the Runner, closes its stream and makes its key fail
  at once. Its offered tasks go back to `Queued`; its started ones end
  `Lost` with `runner deregistered`. Its host may deregister it with their
  own token, and the runner with its key.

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

Errors are `application/problem+json` (RFC 9457) with a `detail`.
A `403` with `"reason":"host_token_invalid"` means the coordinator could
not verify the host token or identify a person from it. The coordinator
refuses the stream before sending a hello or any offers. A client can retry
when the host supplies a fresh token.

| Status | When |
|---|---|
| `400` | An invalid body or registration. |
| `403` | Every refusal: no or a wrong credential, a key of a deregistered runner, a host token that doesn't verify or isn't the host's, a person who isn't a member, a runner acting on another's. Each is counted in `beekeeper_refusals_total{endpoint,reason}` and logged as `[AUDIT]`. |
| `404` | An unknown organization or runner. |
| `409` | A task that isn't offered to, or started on, the runner; a runner name that is taken. |
| `503` | This replica isn't the leader, or the token issuer didn't answer. It has a `Retry-After`. |

A runner of one organization never sees or reaches another organization's
task: offers go only to runners of the task's namespace, and every task a
runner names is looked up in its own namespace.
