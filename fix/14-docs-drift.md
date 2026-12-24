# 14 Documentation drift

| | |
|---|---|
| Branch | `docs/drift` |
| Needs | nothing; repeat it after the other fixes |
| Main files | `SECURITY.md`, `ARCHITECTURE.md`, `README.md`, `USER_GUIDE.md` |

## Problem

The documents are detailed, which makes a wrong statement more costly. These were wrong
at `4b3af12`:

| Where | Says | In fact |
|---|---|---|
| `SECURITY.md`, supported versions | No release has been tagged | Tags go up to `v0.2.9` |
| `ARCHITECTURE.md` section 5 | Builds use three init containers, and the Dockerfile and buildpack steps push | `buildJob` has fence, clone, Dockerfile and buildpack as init containers, then a separate push container that alone holds the credential |
| `ARCHITECTURE.md` section 5 | `CreateBuild`, `FinishBuild` and the rest, without builds running one at a time or stopping when replaced | `buildSlot` and `claimBuild` do both |
| `ARCHITECTURE.md` section 4.5 | Polling uses one Job per pass | See fix 01 |
| `ARCHITECTURE.md` section 4.5 | Two loops; the first settles builds | It also fails stale deployments, through `ReconcileDeployments` |
| `ARCHITECTURE.md` section 4.3 | A deployment ends as `active` when applied | `confirmRollout` can later change it to `failed` |
| `ARCHITECTURE.md` section 10 | "Registry unreachable at deploy: deploy proceeds" | `pullAuth` now returns an error for an app that uses the registry |
| `ARCHITECTURE.md` section 1 | `main.go:44`, about 450 lines | It is over 600 lines |

## Steps

1. Check each row against the code before changing the text. Fixes merged since then may
   have settled some.
2. Read both long documents beside the code they describe and add anything else that is
   wrong. Check behaviour, not wording.
3. Correct the statements in the documents' own style. Do not rewrite the rest.
4. Replace line numbers with function names. They go stale without anyone noticing.
5. In `SECURITY.md`, state which versions get fixes. Ask the owner; suggest "the latest
   release only". Keep the warning that the project is not ready for production unless
   the owner says otherwise.
6. In `USER_GUIDE.md`, bring "What is not there yet" up to date.
7. Add a small test or CI step that every `OZYMANDIS_*` variable read in
   `internal/config` appears in `.env.example`, and the other way round. This is the
   one kind of drift that is cheap to catch.

## Done when

- [ ] Every row above is corrected or shown to be already correct
- [ ] No document refers to a line number
- [ ] The variable check fails when one is removed from `.env.example`
