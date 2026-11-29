# beekeeper

Beekeeper coordinates runners and places agent tasks in organization namespaces

For the installation prerequisites, example values and upgrade procedure, see
[Operating Beekeeper](https://github.com/giantswarm/beekeeper/blob/main/docs/operations.md#installing-the-chart).

**Homepage:** <https://github.com/giantswarm/beekeeper>

## Maintainers

| Name | Email | Url |
| ---- | ------ | --- |
| Giant Swarm | <team-bumblebee@giantswarm.io> |  |

## Source Code

* <https://github.com/giantswarm/beekeeper>

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| image.registry | string | `"gsoci.azurecr.io"` |  |
| image.repository | string | `"giantswarm/beekeeper"` |  |
| image.tag | string | `""` | Defaults to the chart's appVersion. Set to the image tag when testing a branch. |
| image.pullPolicy | string | `"IfNotPresent"` |  |
| service.port | int | `8080` | ClusterIP and container port for the runner API and health probes. |
| service.metricsPort | int | `9090` |  |
| oidcCABundle | string | `""` | Public PEM certificates to trust for OIDC discovery and JWKS in addition to the system roots. |
| config.installation | string | `"example"` | Installation name used when registering runners. |
| config.oidc.issuerURL | string | `"https://dex.example.invalid"` | HTTPS URL of the installation's Dex issuer. |
| config.oidc.audience | string | `"beekeeper"` |  |
| config.oidc.usernameClaim | string | `"email"` |  |
| config.oidc.usernamePrefix | string | `""` |  |
| config.oidc.groupsClaim | string | `"groups"` |  |
| config.oidc.groupsPrefix | string | `""` |  |
| config.organizations | list | `[{"name":"example","namespace":"org-example","principal":{"clientID":"example-principal"}}]` | Each namespace must already exist. Names, namespaces and principal client IDs must each be unique. |
| config.hostAccess.group | string | `"beekeeper.giantswarm.io"` |  |
| config.hostAccess.resource | string | `"runners"` |  |
| config.hostAccess.verb | string | `"get"` |  |
| config.leases.heartbeat | string | `"30s"` |  |
| config.leases.offerAnswer | string | `"30s"` |  |
| config.leases.placementFailure | string | `"30s"` |  |
| config.placement.affinityWait | string | `"5m"` |  |
| config.placement.declineBackoff | string | `"10m"` |  |
| config.placement.limits.maxLoad | float | `0.9` |  |
| config.placement.limits.minFreeMemory | string | `"2Gi"` |  |
| config.placement.limits.minFreeDisk | string | `"10Gi"` |  |
| config.placement.limits.minGitHubRemaining | int | `500` |  |
| config.placement.pace.weekLength | string | `"168h"` |  |
| config.placement.pace.shortWindowStop | int | `90` |  |
| config.placement.pace.headroom | int | `10` |  |
| config.placement.pace.staleAfter | string | `"30m"` |  |
| config.placement.pace.reservePerSession.weekly | int | `1` |  |
| config.placement.pace.reservePerSession.shortWindow | int | `5` |  |
| config.retention.tasks | string | `"168h"` |  |
| config.retention.sessions | string | `"720h"` |  |
| resources.requests.cpu | string | `"50m"` |  |
| resources.requests.memory | string | `"64Mi"` |  |
| resources.limits.memory | string | `"256Mi"` |  |
