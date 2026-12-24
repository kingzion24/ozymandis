# Rules for the work in this folder

These apply to every numbered file here. Where a numbered file is more specific,
follow the numbered file.

## Before writing code

1. Read the numbered file to the end, then read every source file it names.
2. Read the package comments in those files. They explain why things are the way
   they are, and several "obvious" simplifications were already tried and
   reverted.
3. Do the file's **Confirm first** section. Line numbers were correct at commit
   `4b3af12` and may have moved, so search by function name.
4. If the problem is not there, stop and say so. Do not invent a different fix.

## Working method

- One numbered file, one branch, one pull request. Use the branch name given.
- Branch from the latest `manhattan`. Never push to `manhattan`.
- Write the failing test first, run it, and see it fail for the reason the file
  describes. A test that passes before the fix is a finding: report it.
- Then try the tempting wrong version of the fix and check that the test catches
  it. Each file names one.
- Assert on what runs or is served, not on a status field.
- Change only what the file asks for. Put other problems you notice in the pull
  request description.

## Commits

- Use the git identity already configured in the repository.
- No `Co-Authored-By` trailer for Claude and no "Generated with" line.
- Match the existing history: a plain sentence as the subject, then a body that
  says what was wrong, what it caused, and what changed.

## Commands

```sh
make generate      # after editing a .templ file
make assets        # templates and stylesheet
make sqlc          # after editing internal/store/queries or a migration
make check         # vet and tests
go tool templ generate && git diff --exit-code -- '*_templ.go'
shellcheck -s sh install.sh upgrade.sh && sh -n install.sh && sh -n upgrade.sh
```

Database tests skip themselves without a database, and a skip looks like a pass.
Always set this, then look for `SKIP` in verbose output:

```sh
docker run -d --name oz-test-pg -p 5432:5432 \
  -e POSTGRES_USER=ozymandis -e POSTGRES_PASSWORD=ozymandis \
  -e POSTGRES_DB=ozymandis postgres:16-alpine
export OZYMANDIS_TEST_DATABASE_URL="postgres://ozymandis:ozymandis@localhost:5432/ozymandis?sslmode=disable"
go test ./... -race -count=1 -v 2>&1 | grep -- '--- SKIP'
```

Generated files are committed: `*_templ.go`, `internal/web/assets/css/app.css`
and `internal/store/dbgen`. Never edit them by hand.

## Rules the codebase depends on

- No Kubernetes types outside `internal/orchestrator/k8s`.
- Optional abilities are separate interfaces found by type assertion
  (`Builder`, `Runner`, `NodeManager`, `HTTPLogger`, `Executor`). Do not add
  them to `Orchestrator`.
- Every resource table has `owner_id` and every query filters by it. A table that
  belongs to the whole install needs an entry, with a reason, in the `exempt`
  map in `internal/store/store_test.go`.
- A credential is sealed with `secret.Keeper` or refused. Never store or log one
  readable.
- Build steps that run repository code never hold the registry credential.
- An unreachable cluster is not evidence that something failed.
- A write made while finishing or failing something uses its own short context,
  detached from the caller's.
- Anything in a pod template that comes from a map is sorted, or every apply
  restarts the app.
- `cmd/oz` imports nothing from the server except `internal/appspec`.
- CI rejects declarations in `cmd` and `internal` whose names contain `Tenant`,
  `Wallet`, `Billing`, `Invoice` or `Subscription`.

## Migrations

- Use the number after the highest in `internal/store/migrations`. Check again
  just before opening the pull request.
- Never edit a migration that has shipped.
- They run at startup against live data, and the previous binary may run against
  the new schema after a rollback. Add columns with defaults. Do not drop or
  rename a column in the release that stops using it.
- Write the `Down` section.

## Comments and interface text

Comments here explain why, and what goes wrong otherwise. Do the same, briefly.
A new visual state goes in the gallery (`internal/web/gallery_test.go`). Error
messages say what happened and what to do.

## Do not

- Tag, release, or run the `tag` or `release` workflow. A release deploys to the
  production server.
- Connect to, or change, any real server or cluster. Use a throwaway local one,
  such as k3d.
- Add a direct dependency without asking.
- Weaken a security context, a network policy, or an existing test to get a
  change through.

## Stop and ask when

- **Confirm first** does not match what you find.
- A step would change data already stored in a way that cannot be undone.
- The fix needs a decision the file does not make.
- The step is in the owner's list in [README.md](README.md).

## Finishing

A pull request is ready when:

- `make check` passes with no unexpected skips
- generated files are current
- the file's **Done when** list is true, each point checked and not assumed
- `README.md`, `ARCHITECTURE.md`, `USER_GUIDE.md` and `.env.example` match the
  new behaviour where it changed
- the box in `fix/README.md` is ticked
- the description follows `.github/PULL_REQUEST_TEMPLATE.md` and says plainly
  what was not tested
