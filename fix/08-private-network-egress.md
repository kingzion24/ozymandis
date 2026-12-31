# 08 Private network egress

| | |
|---|---|
| Branch | `harden/private-egress` |
| Needs | nothing |
| Main files | `internal/orchestrator/k8s/namespace.go`, `internal/orchestrator/k8s/client.go`, `internal/config/config.go`, `internal/backup/service.go` |

## Goal

`internetEgressRule` means "the internet, and nothing inside". Today it leaves out
only the cluster's pod and Service ranges. Make it leave out every range that is not
the internet, with an explicit way to allow the ones an install needs.

## Confirm first

`internetEgressRule` has `WithExcept(clusterPodCIDR, clusterServiceCIDR)` and
nothing else. It is used by both app namespaces and the build namespace.

## Design

Leave out these ranges by default:

| Range | What it is |
|---|---|
| `10.0.0.0/8` | private, and includes the K3s pod and Service ranges |
| `172.16.0.0/12` | private |
| `192.168.0.0/16` | private |
| `100.64.0.0/10` | shared address space, used by overlay networks |
| `169.254.0.0/16` | link-local, used by cloud metadata services |

Same-owner traffic, DNS and the ingress controller have their own rules and are not
affected.

Add `OZYMANDIS_EGRESS_ALLOW`, a comma-separated list of addresses or ranges that
apps and builds may reach. It becomes an extra egress rule. Empty is the default.

**This can break something that works today.** The policy covers every pod in an app's
namespace, including backup tasks. `backup.Destination.Validate` deliberately accepts
plain `http` to a private address, so an install may be backing up to a MinIO server
on a private network. After this change those backups stop unless the address is
allowed. The code must notice and say so.

## Steps

1. Replace the two constants with one sorted list, each entry with a short comment.
   Keep `10.42.0.0/16` and `10.43.0.0/16` out of it, since `10.0.0.0/8` covers them,
   and update the comment that explains them.
2. Add the setting to `config.go`:
   - Parse with `netip.ParsePrefix`, turning a bare address into a `/32`.
   - Reject invalid entries, `0.0.0.0/0`, and anything overlapping `10.42.0.0/16` or
     `10.43.0.0/16`, with a message saying which entry and why.
3. Pass it through `k8s.Config` to the orchestrator. Add the extra rule to app and
   build namespaces.
4. Backups: when a destination is saved or used, and its host is a private address
   outside the allowed list, return an error naming the setting and the value to
   add. Resolve a host name to decide. If it cannot be resolved, allow the save and
   log a warning.
5. Registry: do the same check for a registry on a private address, because the push
   step runs under the same policy. The ingress controller's own rule still applies.
6. At startup, log the allowed list and list any saved backup destination or
   registry that the policy will block.
7. Write the release note first. It should say what changes, who is affected and the
   exact line to add.
8. Document the setting in `.env.example`, `README.md` and the isolation section of
   `USER_GUIDE.md`.

The policy cannot cover the node's own public address, because apps may legitimately
call their own public host names there. Keep the existing comment about using a host
firewall for that, and repeat it in the guide.

Existing apps get the new policy on their next deploy.

## Tests

- The generated policy leaves out all five ranges, for apps and for builds. **Fails
  on the old code.**
- An allowed address appears as its own rule and removes nothing from the list.
- An entry overlapping the cluster's ranges is refused at startup.
- Saving a backup destination on a private address without allowing it is refused
  with a message naming the setting.
- Same-owner, DNS and ingress rules are unchanged.

**Tempting wrong version:** adding the ranges and stopping there. Private backups
would fail at night with a timeout.

## Check on a real cluster

The fake client does not enforce policies. On k3d or K3s:

- From an app pod, a public https address answers.
- From an app pod, a service on the host's private network times out.
- With that address in `OZYMANDIS_EGRESS_ALLOW` and a redeploy, it answers.
- A build still clones, pulls its base image and pushes.
- An app still reaches its own database app.

## Done when

- [ ] All five checks above have recorded results
- [ ] An install that needs a private address is told so before a backup fails
