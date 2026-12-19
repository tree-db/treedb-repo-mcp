# Publish a qualified MCP bundle

Keep TREEDB_RELEASE_ENABLED false until reviewed main merges and tag rules
are enforced. Configure two active repository rulesets for refs/tags/v*
without exclusions. Restrict creation with only the writer App allowed to
bypass. Deny updates and deletion separately with no bypass. Require
main-only environments. Require approval for release-publisher.

* In dependency-updates, UPDATE_APP_ID and UPDATE_APP_PRIVATE_KEY need
  Actions, contents and pull request write here. Enable REVIEWED_AUTO_MERGE
  only if required approvals and CI cannot be bypassed.
* In release-publisher, WRITER_APP_ID and WRITER_APP_PRIVATE_KEY need
  contents write, Actions and administration read here. Only sync creates
  tags. The separate release workflow can upload assets at an existing tag.
* Configure READER_APP_ID and READER_APP_PRIVATE_KEY in dependency-updates
  and release-publisher. Request contents and Actions read across all
  four repositories. Also configure this reader in the main-only
  release-evidence environment for authorization, asset upload and finalization.
  MCP requires issues and Actions variables read for the owner hold.
  Use a separate main-only release-callback environment
  with CALLBACK_APP_ID and CALLBACK_APP_PRIVATE_KEY for Actions write
  on the engine only. Store IDs as variables and private keys as secrets.
  For a sole maintainer, keep auto-merge off, require current CI and
  resolved discussions, record independent agent review and merge manually.
  Publisher approval remains required.
  When no release is outstanding, the daily sweep repeats
  the callback for the latest verified completion. The engine also sweeps
  older tracking issues independently. Set FIRST_STABLE for the first stable MCP version.
  Subsequent releases increment MCP's patch version.

Before enabling, dispatch the engine's `reconcile-release.yml` with
`check_access=true`. Require successful repository variable, workflow and
commit reads for all four repositories. The installed reader reports
`actions_variables`. The v2 token action parses `permission-actions-variables`
as that grant even though its input metadata warns about the name.
Repeat the [live access check](https://github.com/tree-db/treedb/actions/runs/50452951715)
when changing the token action or installation grants. A warning alone
cannot establish that the owner hold is readable.

Run `python3 -B -m unittest discover -s .github/release/l`
and verify the controls in a private rehearsal. Check all owner holds,
including #556 and the CLI shutdown investigation #593. Stop publication
by setting TREEDB_RELEASE_ENABLED=false. If packages/pi-treedb changed,
obtain an explicit owner clearance comment on #556 of the exact form
`Clear MCP release hold #556 for packages/pi-treedb: BASE..SHA.` Replace
BASE and SHA with the previous stable commit (40 zeros for first release)
and candidate commit. Set MCP_PI_RELEASE_CLEARANCE_COMMENT to its numeric
ID. Remove the variable to withdraw clearance. No npm release or service
deployment is included.

Run `gh workflow run sync-treedb.yml --ref main -f engine_tag="$TAG"` for
a qualified engine tag or allow the 08:39 UTC daily sweep to select the
oldest outstanding version. Review any dependency PR. After merge, dispatch
again. The workflow checks main CI, qualifies the released module, binds
all four archives and Darwin bridge evidence and schedules promotion on
that commit. Manual release.yml without authorization remains a dry run.

On interruption, submit a fresh sync for the same engine tag. Preserve
the original sync run and authorization artifact. Sync recovers the
original promotion and permits only missing assets with matching hashes.
Inspect the run URLs and publication.json. After three promotion attempts,
an expired artifact or any conflicting digest, stop for maintainer review.
Never replace uploaded bytes, rebuild a tagged bundle or move a tag.
