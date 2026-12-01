# Releasing TiUP

The `release-tiup` workflow (`.github/workflows/release-tiup.yaml`) builds the TiUP
driver and components, publishes six components to a TiUP mirror
(`playground-ng` only when the build produced that binary), and uploads the
all-in-one tarball to the GitHub release when the run is a `release` event.

## Mirror environments

The mirror address and the signing key are bound per GitHub Environment, so a job
can only use the pair for the mirror it publishes to:

| Environment | Trigger | Secrets |
| --- | --- | --- |
| `staging` | `workflow_dispatch` with `staging-mirror: true` | `TIUP_SERVER`, `TIUP_COMP_KEY` |
| `production` | `push` to `master`, `release`, `workflow_dispatch` with `staging-mirror: false` | `TIUP_SERVER`, `TIUP_COMP_KEY` |

- `TIUP_SERVER` — mirror base URL. Examples: `http://tiup.pingcap.net:8988`
  (staging) and `http://tiup.pingcap.net:8987` (production). A trailing slash is
  tolerated.
- `TIUP_COMP_KEY` — base64 of that mirror's `private.json` owner key. Staging and
  production have **different** owner keys; never use one for the other.

The environments intentionally have no required reviewers and no deployment
branch policy: a release runs four matrix jobs, so a reviewer gate would produce
four approvals per release.

## Setup or change

Requires repository admin.

```bash
# create the environments (no protection rules)
gh api -X PUT repos/pingcap/tiup/environments/staging
gh api -X PUT repos/pingcap/tiup/environments/production

# mirror URL
gh secret set TIUP_SERVER --env staging --repo pingcap/tiup --body "http://tiup.pingcap.net:8988"
gh secret set TIUP_SERVER --env production --repo pingcap/tiup --body "http://tiup.pingcap.net:8987"

# owner key, base64-encoded on one line
base64 < /path/to/staging-private.json | tr -d '\n' \
  | gh secret set TIUP_COMP_KEY --env staging --repo pingcap/tiup
base64 < /path/to/production-private.json | tr -d '\n' \
  | gh secret set TIUP_COMP_KEY --env production --repo pingcap/tiup
```

To change a mirror address or rotate a key, update the affected secret(s) on that
environment; no workflow change is needed. When switching to a mirror with a
different owner key, update `TIUP_SERVER` and `TIUP_COMP_KEY` together.

## How the workflow runs

1. `prepare` selects `staging` only for a `workflow_dispatch` with
   `staging-mirror: true` (otherwise `production`) and resolves the exact commit,
   version and refs from the release ref; it does not compile.
2. `build` (GitHub-hosted, 4-way matrix) checks out the commit recorded by
   `prepare`, builds the components for each OS/arch, writes the checksums, and
   uploads `bin/` plus the checksum file as an artifact. The linux/amd64 leg also
   uploads `bin/tiup` as the driver used for publishing.
3. `release` (self-hosted, 4-way matrix) runs only the mirror interaction:
   downloads the build output and the driver, fetches `root.json` from the
   selected mirror, packages the components, and publishes them. Only a
   `release` event also uploads the all-in-one tarball to the GitHub release;
   `workflow_dispatch` and `push` runs publish to the mirror without attaching a
   release asset.
4. `brew-upgrade` runs after a `release` event.

`master` pushes ignore `OWNERS`, `.github/**`, `**.md`, `doc/**`, `**.html`,
`CNAME`, `LICENSE` and `embed/templates/examples/**`, so an OWNERS-only,
workflow-only or docs-only merge does not publish a nightly. No other branch
triggers the workflow; use `workflow_dispatch` with `staging-mirror: true` to
exercise it against the staging mirror.

If `TIUP_SERVER` or `TIUP_COMP_KEY` is empty, the `release` job fails before any
publish; there is no fallback to another mirror or another key.

## Verify a staging run

1. Run the workflow with `git-ref: master` and `staging-mirror: true`.
2. Check that the run page shows the `staging` deployment environment.
3. Check the logs: `build` contains the component builds and checksums (the
   linux/amd64 leg also uploads the driver); `release` contains `tiup --version`
   and does **not** request `tiup-linux-amd64.tar.gz`. The logs do not show the
   mirror URL (`TIUP_SERVER` is masked), so they cannot prove the destination.
   Instead, compare the `Mirror fingerprint` line (SHA-256 of the configured URL)
   with the expected staging URL:
   `printf '%s' "http://tiup.pingcap.net:8988" | sha256sum`.
4. Check the published component manifest: `signatures[].keyid` must equal the
   staging `index.json` owner key id.

Step 3 reads the run after it finished, so it cannot prevent a publish to the
wrong mirror: the `staging` environment has no reviewer gate, and a run whose
`TIUP_SERVER` holds the production URL publishes the staging build to the
production mirror before the fingerprint can be compared. Keep the `staging`
secrets correct; check them when you set the environment up or rotate them.

## Rollback

- Revert the workflow commit to restore the previous behavior, or
- change the environment's `TIUP_SERVER` and `TIUP_COMP_KEY` together to point
  at another mirror.
- Re-publishing a staging or other non-formal version overwrites it. The publish
  path does not reject re-publishing a released `vX.Y.Z` either: the component's
  owner can overwrite the archive of an existing version, so treat released
  versions as immutable by convention and never re-publish them.

### Finish a partially published version

The four `release` legs publish component by component, so a leg can stop after
it already wrote some components. That version then stays on the mirror, and
neither rollback option above removes it. Finish it instead:

- Re-run only the failed jobs. The failed leg republishes its own components and
  overwrites the version it had already written; the legs that succeeded are not
  re-run, so the version stays the one the original run resolved.
- A re-run downloads the `build` artifacts instead of rebuilding them, and those
  artifacts are kept for 14 days. Past that window, re-run all jobs of the same
  run so `build` recreates them; GitHub accepts a re-run for 30 days after the
  run started.
- A `master` push run can also be finished with `workflow_dispatch`, but pass
  `git-ref: master` and only while `master` still points at the commit the run
  built. A commit SHA is checked out detached, which derives a `-HEAD` version
  instead of the original `-nightly-N` one.
- Do not finish a `release` run with `workflow_dispatch`: a dispatch derives a
  non-formal version from `git describe`, so it publishes that version instead
  of the released `vX.Y.Z`.
- Past both windows nothing in the workflow can recreate the artifacts. Run the
  `Package components` and `Publish packages` steps of the failed leg locally
  against the same mirror, passing the `REL_VER` the original run resolved, so
  the components land under the original version.

## Troubleshooting

| Symptom | Likely cause |
| --- | --- |
| `environment is missing TIUP_SERVER or TIUP_COMP_KEY` | secrets not configured on that environment |
| `The server refused, make sure you have access to this component` | wrong owner key for this mirror, or the key was rotated |
| `root.json` fetch fails | mirror unreachable, or `https` used against an endpoint that only serves HTTP |
| A matrix job fails right after packaging | artifact download failed, or the mirror rejected the upload |
