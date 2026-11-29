# Configuration

`beekeeper serve --config <file>` reads one YAML file. Unset values take the
defaults below. Beekeeper refuses to start with a file that is invalid or
has a field it doesn't know, and says which.

```yaml
installation: example                 # required: the installation runners register on
listen:
  api: ":8080"                        # the runner API, the MCP endpoint, /healthz and /readyz
  metrics: ":9090"                    # Prometheus metrics at /metrics
oidc:
  issuerURL: https://dex.example.io   # required, https; keys come from its discovery and JWKS
  caFile: /etc/beekeeper/dex-ca.pem   # optional: a CA bundle trusted besides the system's
  audience: beekeeper                 # required: Beekeeper's client ID; every token's aud must contain it
  usernameClaim: email                # a person's token maps to a Kubernetes username and groups,
  usernamePrefix: ""                  # as the kube-apiserver maps it
  groupsClaim: groups
  groupsPrefix: ""
organizations:                        # required: the only source of the namespace, organization and principal map
  - name: bumblebee                   # a DNS label, unique
    namespace: org-bumblebee          # a DNS label, unique: holds its runners, tasks, sessions and subscriptions
    principal: {clientID: bumblebee-principal}   # unique, not oidc.audience
hostAccess:                           # the SubjectAccessReview that makes a person a member
  group: beekeeper.giantswarm.io
  resource: runners
  verb: get
leases:
  heartbeat: 30s                      # at least 3s; runners send a heartbeat every third of it
  offerAnswer: 30s
  placementFailure: 30s
placement:
  affinityWait: 5m
  declineBackoff: 10m
  limits:                             # default pressure bounds for runners that set none
    maxLoad: 0.9
    minFreeMemory: 2Gi
    minFreeDisk: 10Gi
    minGitHubRemaining: 500
  pace:                               # default pace rules for subscriptions that set none
    weekLength: 168h
    shortWindowStop: 90
    headroom: 10
    staleAfter: 30m
    reservePerSession: {weekly: 1, shortWindow: 5}
retention:
  tasks: 168h                         # ended tasks are deleted this long after they ended
  sessions: 720h                      # ended sessions likewise
leaderElection:
  namespace: ""                       # the Lease's namespace; empty is the one Beekeeper runs in
  name: beekeeper
```

## Who is who

- The organization's **principal** is a token whose `azp` is the
  organization's `principal.clientID` and whose `sub` is that client's own
  subject at Dex (no person signed in through the client), without an `act`
  claim. Only it may offer, cancel and follow the organization's tasks and
  ask for capacity.
- Every other token is a **person**'s. `usernameClaim` must hold their
  username; with `email`, an `email_verified` of `false` is refused. A
  person is a **member** of an organization when a SubjectAccessReview of
  `hostAccess` in its namespace allows them.

See [the runner API](runner-api.md) for how runners authenticate, and
[placement](placement.md) for the leases' and the policy's effect.

## The issuer

Discovery and the JWKS share one HTTP client, which trusts the system's
roots and `caFile`. No issuer address is filtered: a private or loopback
issuer, such as a lab Dex with its own CA, works like any other. Beekeeper
discovers the issuer at startup.

- an issuer that doesn't answer (a refused connection, a timeout, a 5xx) is
  answered `503` with `Retry-After`. The next request retries discovery.
- one that answers wrongly (an untrusted certificate, a 4xx, a different
  issuer) returns `403`. Beekeeper remembers a discovery configuration error
  until it restarts.
