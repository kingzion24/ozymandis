# 04 Default CPU and memory

| | |
|---|---|
| Branch | `fix/default-resources` |
| Needs | nothing |
| Main files | `internal/orchestrator/orchestrator.go`, `internal/orchestrator/k8s/namespace.go`, `internal/web/pages.templ`, `USER_GUIDE.md` |

## Problem

An app that sets nothing gets a request and a limit of 100m CPU and 128Mi memory.
`ensureLimitRange` uses the same figure for both.

- 100m is a tenth of a core. Many Node, Python and JVM apps take far longer to
  start when held to it.
- 128Mi is below what many of those apps need to start, so they are killed for
  memory. That looks like the app being broken.

A request is what the scheduler reserves. A limit is the most a container may use.
They answer different questions and should not be equal by default.

## Design

| | Request | Limit |
|---|---|---|
| CPU | 50m | 1 |
| Memory | 128Mi | 512Mi |

The maximum stays at 2 CPU and 4Gi. Reserving less CPU also lets more apps fit on
a small server.

The cost is that apps can together use more memory than the node has. The kernel
then kills something, most likely a container well over its request. Explain this
in the comment and in the user guide.

## Steps

1. Add `DefaultCPURequest` and `DefaultMemoryRequest` to `ResourceLimits`, to
   `DefaultLimits` and to `OrDefaults`. `DefaultCPU` and `DefaultMemory` keep
   meaning the default limit; say so in their comments.
2. In `ensureLimitRange`, build the default request from the new fields.
3. Check `EffectiveLimits`. It gives an app a limit equal to its request when the
   request is larger than the default limit. That stays correct with the new
   figures; confirm it with a test.
4. Add the opposite case. An app may set a limit **below** the default request. Its
   request must not then exceed its limit, or the pod is refused. Kubernetes
   normally copies the limit to a missing request before the LimitRange applies.
   Prove it on a real cluster, not with the fake client.
5. Update the resources form in `pages.templ`: the placeholders and the sentence
   showing the defaults. Read the figures from `DefaultLimits` rather than typing
   them.
6. Update "Giving an app more than the default" in `USER_GUIDE.md`, and the
   comments in `task.go` that mention 128Mi.

Existing apps change when they next deploy, because `apply` calls
`EnsureNamespace`, which rewrites the LimitRange. Running pods are not touched.

## Tests

- The LimitRange has a default request lower than its default limit. **Fails on
  the old code.**
- Update `TestEnsureNamespace` in `k8s_test.go`, which asserts `100m`. It should
  assert both figures.
- `bounds_test.go` checks that a task's memory limit is above the default. 1Gi
  still is.
- Table test for `EffectiveLimits`: nothing set; request below, equal to and above
  the default limit; an explicit limit.

**Tempting wrong version:** raising the shared figure to 1 CPU and 512Mi for both
request and limit. A 2-core server would then schedule about two apps.

## Done when

- [ ] On a real cluster, an app with no resource settings shows 50m/1 CPU and
      128Mi/512Mi memory in `kubectl describe pod`
- [ ] An app with only `--memory-limit 64Mi` starts
- [ ] An app with only `--memory-request 1Gi` starts
- [ ] The dashboard and the guide show the new figures (`oz status` prints only what an
      app has set, on purpose)
