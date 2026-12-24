# 10 Release workflow

| | |
|---|---|
| Branch | `harden/release-workflow` |
| Needs | nothing |
| Main files | `.github/workflows/*.yml`, new `.github/dependabot.yml`, new `build/host/` files |

## Goal

The release workflow can change the production server, so everything it runs should
be fixed to a reviewed version, and the access it holds should do one thing only.

## Confirm first

- Actions are referenced by version tags such as `@v4`, which their owners can move.
- The deploy job signs in with an administrator account and fetches the upgrade
  script while running.

## Steps

### 1. Pin every action

Replace each `uses: owner/action@vN` in all four workflows with the full commit, and
keep the version as a comment:

```yaml
- uses: actions/checkout@<40-character commit> # v4.x.y
```

Find each commit with `gh api repos/OWNER/REPO/commits/TAG --jq .sha`. Do not write
one from memory. Start with the third-party action that joins the private network.

### 2. Keep the pins current

Add `.github/dependabot.yml` for `github-actions` and `gomod`, weekly, with grouped
updates.

### 3. Narrow what the deploy job can do

Prepare these files. The owner installs them.

- `build/host/ozymandis-deploy`: takes exactly one argument, accepts it only if it
  matches `^v[0-9]+\.[0-9]+\.[0-9]+$`, then runs the locally installed upgrade script
  with that version. No other option, no environment passed through.
- `build/host/sudoers-ozymandis-deploy`: lets a `deploy` user run that one command as
  root without a password, and nothing else.
- Change the workflow to sign in as `deploy` and run only
  `sudo ozymandis-deploy "$VERSION"`.
- Install `upgrade.sh` on the server as part of each release, so that a deploy does
  not download and run a script as an administrator.

Keep the old deploy step until the owner confirms the new one works. Then remove it
in a second pull request.

### 4. Ask before production

Put the deploy job in a GitHub environment called `production`, so that the owner can
require approval. Add a `concurrency` group so two deploys cannot overlap.

### 5. Scan for known vulnerabilities

Add a `govulncheck ./...` step to `ci.yml`, with a pinned version. It must fail the
job when a vulnerable function is reachable.

### 6. Reduce permissions

Set `permissions: contents: read` at the top of `release.yml` and give
`contents: write` only to the job that publishes. The deploy job needs neither.

### 7. Optional: attest the artifacts

`actions/attest-build-provenance` records which workflow built each archive. The
checksum file is published beside the archives, so on its own it catches a damaged
download but not a replaced one. Document how to verify with
`gh attestation verify`. Do not make the installer depend on it.

## Tests

- `actionlint` passes on every workflow.
- `grep -rnE 'uses: [^#]+@v[0-9]' .github/workflows` finds nothing.
- `ozymandis-deploy` refuses: no argument, two arguments, `v1.2.3; id`, `--help`,
  `v1.2`, an empty string, and a version followed by a newline and more text.
- `visudo -cf` accepts the sudoers file.
- `shellcheck` passes on the script, and CI runs it.

**Tempting wrong version:** a sudoers rule that allows `upgrade.sh *`. The star
matches any arguments.

## Done when

- [ ] No workflow uses a movable reference
- [ ] The deploy account can do one thing, shown by trying something else
- [ ] CI fails on a reachable known vulnerability

## Owner's steps

1. Create the `deploy` user and install the two files on the server.
2. Change the private network's access rule so CI may sign in only as `deploy`.
3. Create the `production` environment in the repository's settings.
4. Run one release and confirm it before the old path is removed.
