# Beekeeper MCP tools

Connect a streamable HTTP client to `/mcp` on the API listener. Every request,
including discovery and tool listing, needs an unexpired bearer token issued
by the configured OIDC issuer for Beekeeper's audience.

| Tool | Caller | Arguments and result |
| --- | --- | --- |
| `context_bundle` | Organization principal | Supply `repo` and optional `issue`, `branch`, `culprit`, `pr` and `verdict`. Returns `bundle` and `contents`. |
| `offer_task` | Organization principal | Supply `kind`, `class`, `subject` and an idempotency key. Returns `handle`, `state` and the placement `reason`. |
| `cancel_task` | Organization principal | Supply `handle` and an optional `reason`. Returns `handle` and `state`. |
| `capacity` | Organization principal | Supply `kind` and optional `fields`, `class` (default `starting`), `capabilities` and `harness`. Returns `available`, `gate`, `reason`, `runner`, `harness`, `subscription` and `provider`. |
| `task` | Organization principal | Supply `handle` to read the current state, outcome, placement, heartbeat age in seconds, progress, result and whether its session is `verified`. |
| `list_sessions` | Organization principal | Supply `subject` and optional `repo` and `branch`. Returns `count` and `items`, the subject's sessions oldest first, each with its task, kind, repository, branch, runner, host, harness, model, subscription, state, outcome, times, progress, transcript and `verified`. |
| `register_runner` | Organization member | Takes the registration arguments, creates or updates your runner, and returns `runner` and whether it was `created`. |
| `deregister_runner` | Runner's host with current membership | Supply `organization` and `runner` to remove the runner. Returns `{}`. |
| `list_runners` | Organization member or its principal | People supply `organization`. A principal can omit it. Returns `count` and a `runners` array with name, host, slots, used slots, focus, purposes, harnesses, capabilities, connection state and last seen time. |

A muster Workflow calls with its organization's Dex client credentials. The
verified token selects its organization. A person connecting through muster uses a token
exchanged for Beekeeper's audience. Beekeeper checks namespace membership
with a SubjectAccessReview. A member calling a principal-only tool receives
an MCP error. The refusal increments `beekeeper_refusals_total` and produces
an `[AUDIT]` log entry with the tool name and caller. A principal naming a
handle its organization doesn't have gets `not found`, whether or not another
organization has it, and is counted and audited with reason `not_found`.

Supply the offer's key as `arguments.key` or in the call's
`params._meta["giantswarm.io/idempotency-key"]`. If supplied in both places,
the values must agree. Reusing the key returns the existing task in that
organization. Optional offer arguments include `repo`, `branch`, `priority`,
`fields`, `requires`, `capabilities`, `prefer`, `context` and `deadline`.
A field value may be a string or an array of strings. Extra arguments are
passed to the session as inputs.

The read-only, idempotent `context_bundle` tool takes a repository in
`owner/name` form, a GitHub issue URL, a git branch name, a culprit (7–40 hex
commit SHA or GitHub commit or PR URL), a positive PR number (integer or decimal
string) and a JSON verdict. Only `repo` is required. An empty string or `null`
omits an optional input. Pass `bundle` as the offer's `context`. It is a
stateless `bk1.` reference encoding the inputs, limited to 4096 bytes.
`contents` previews the version 1 bundle with its organization, inputs and up
to five earlier tasks for that issue, newest first, including reported results
and transcript locations. Without an issue the history is empty. Beekeeper
rebuilds the contents at delivery. It drops older history and then shortens the
newest summary to fit 16 KiB. A limited history sets `truncated` to `true`.

A task's `result` is the structured result its session ended with. Every
field is present: a field the session left out is an empty string or list.

| Field | Meaning |
| --- | --- |
| `summary` | What the session did, in a few sentences. |
| `commits` | The SHAs it pushed. |
| `findings`, `questions` | Problems it found outside its task; what it needs a person to answer. |
| `head` | The SHA of the branch head it leaves: its last push, or the head it reviewed or tested. |
| `verdict` | Its verdict on the task, such as `approved` or `changed` for a test, `proven` for a proof. |
| `record` | A review's record, in Markdown, for the pull request. |
| `proofs` | The proof plan a review confirmed: `{item: {text, proof}, answer}` per acceptance criterion. |
| `culprit` | The SHA of the commit a bisect found. |

A session is `verified` when Beekeeper holds its own record of the session's
end: the runner it was placed on reported the outcome, progress and result
over the runner API, authenticated as that runner, whatever the outcome. A
running session is not verified, and neither is one that ended by its lease,
by its runner's removal, or by a cancel its runner never confirmed. `task`
answers for the task's current session. Until runners sign session records,
this is the verification a workflow's gates read; signed records will make it
the record's signature, checked against the runner's key.

The other read-only tools are `capacity`, `task`, `list_sessions` and `list_runners`. A capacity
hold carries the same gate and reason as placement, including slot counts
or pressure readings where applicable. Registration uses the same arguments
and rules as the [runner API](runner-api.md#register-and-deregister).
