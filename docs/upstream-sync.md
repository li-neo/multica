# Fork and upstream sync

This repository is a long-lived fork of [multica-ai/multica](https://github.com/multica-ai/multica) with local customizations. This document is the operating procedure for keeping the fork current without losing those customizations.

The repository-level summary lives at the end of [AGENTS.md](../AGENTS.md#fork-workflow). This file is the full procedure.

## Remote topology

| Remote | Repository | Direction |
| --- | --- | --- |
| `origin` | `li-neo/multica` | Read and write. The fork, its `main`, and all feature branches live here. |
| `upstream` | `multica-ai/multica` | Read only. Never push, never open PRs against it. |

A fresh clone should be set up once:

```bash
git clone https://github.com/li-neo/multica.git
cd multica
git remote add upstream https://github.com/multica-ai/multica.git
git fetch origin --prune
git fetch upstream --prune --tags
git branch --set-upstream-to=origin/main main
gh repo set-default li-neo/multica
```

`gh` treats a clone whose `origin` is a fork as a child of the parent repository, so without `gh repo set-default` its commands (`repo view`, `issue`, `pr create`) operate on `multica-ai/multica`, not on the fork. Set it once per clone. Check with `git remote -v` that `origin` is the fork; an inverted setup silently pushes to the wrong place.

The local checkout this document was written in was normalized from an older setup where `origin` was upstream and `fork` was the fork. If you see `fork` in `git remote`, rename as above.

## Branch model

| Branch | Role | Rules |
| --- | --- | --- |
| `main` | Fork integration branch. Contains upstream plus merged custom work. Published to `origin`. | PR-only. No direct commits, no rebase, no force-push. CI runs on pushes and PRs to `main`. |
| `sync/upstream-<YYYYMMDD>` | One upstream sync, short-lived. | Merged into `main` with a **merge commit**, never squashed. Deleted after merge. |
| `<type>/<slug>` | Custom feature work, e.g. `feat/neoli-branding`. | Branched from `main`, merged back by squash PR, short-lived. |

`upstream/main` is a remote-tracking ref, not a branch you commit on. Tags are fetched from upstream unchanged; the fork does not create release tags of its own unless it publishes releases.

**Merge, not rebase, for anything that is already on `main`.** Rebasing `main` rewrites published history, breaks open PRs, and forces every other checkout to reset. Rebase is only appropriate for your own feature branch that has not been merged, and even then merge once the branch is pushed and under review.

## Sync rhythm

- Sync **weekly** on a fixed day, even when nothing is needed. Small merges have few conflicts.
- Sync **before starting** a feature that touches a file in the hot-file list below, so you resolve upstream first and write your change on top.
- Sync **when upstream ships a fix or tag you need**; `git fetch upstream --tags` and check `git tag --sort=-creatordate | head`.

## Sync procedure

Do the whole procedure on a `sync/upstream-<date>` branch. Never resolve conflicts directly on `main`.

### 0. Preconditions

```bash
git status --short          # must be clean apart from the CLAUDE.md note below
git switch main
git checkout -- CLAUDE.md   # discard the daemon-managed runtime block
git pull --ff-only origin main
```

The Multica daemon appends a managed runtime block to `CLAUDE.md` on every agent run. `CLAUDE.md` is tracked upstream, so it is dirty most of the time even though nobody edited it, and an upstream pull or merge that touches `CLAUDE.md` refuses to run over it. Discard the block before syncing — the daemon rewrites it on the next run. Never commit that block, and never resolve an upstream conflict in `CLAUDE.md` by keeping local content.

### 1. Fetch and record the starting point

```bash
git fetch origin --prune
git fetch upstream --prune --tags
git switch -c sync/upstream-$(date +%Y%m%d)
PREV_UPSTREAM=$(git rev-parse upstream/main)
git tag -f "sync/pre-$(date +%Y%m%d)" main
git log --oneline "$PREV_UPSTREAM"..main     # current fork delta, should match the inventory
```

Keep the tag: it is the rollback point if the merge goes wrong.

### 2. Merge upstream

```bash
git merge upstream/main
```

Resolve conflicts according to the table below. Do not run `git checkout --ours .` or `--theirs .` wholesale; that is how customizations disappear.

### 3. Verify the result

```bash
git merge-base --is-ancestor upstream/main HEAD && echo "upstream ancestry OK"
git log --oneline upstream/main..HEAD         # must equal the fork delta inventory
git diff --stat upstream/main..HEAD           # only intended fork files
```

If the sync branch does not contain `upstream/main` as an ancestor, the merge was squashed or upstream commits were dropped — stop and redo it. Repeat the ancestry check on `main` after the PR is merged: `git merge-base --is-ancestor upstream/main origin/main`.

### 4. Run checks

Match the scope of what upstream brought in, per [AGENTS.md](../AGENTS.md#development-and-verification):

```bash
pnpm typecheck && pnpm lint && pnpm test
make test        # Go backend
make check       # combined, required before merging to main
```

A docs-only upstream sync may use `git diff --check` instead; say so in the PR description.

### 5. Merge to main with a merge commit

```bash
git push -u origin sync/upstream-$(date +%Y%m%d)
gh pr create --base main --title "chore(sync): upstream <tag-or-sha>"
```

Merge the PR with **Create a merge commit**. The fork must allow merge commits in its repository settings. A squashed sync severs the link to upstream history and makes every later sync re-apply the same upstream commits, which is the single worst failure mode of this workflow.

After the merge, update `main` locally (`git switch main && git pull --ff-only origin main`), repeat the ancestry check, delete the sync branch, and add a row to the sync log below with the upstream SHA or tag.

## Conflict-hot files

These files change most often upstream (measured over recent upstream history) or have fork-specific content. Resolve them by policy, not by feel.

| File(s) | Why it conflicts | Policy |
| --- | --- | --- |
| `server/pkg/db/generated/**`, `packages/core/paths/reserved-slugs.ts` | Generated by `make sqlc` / `pnpm generate:reserved-slugs` | Take upstream's side, then regenerate and commit the generator output. Never hand-merge. |
| `pnpm-lock.yaml` | Rewritten by every dependency change | Never hand-merge. Take upstream's lockfile, then `pnpm install` to reconcile it with both sides' `package.json`; commit the result. |
| `packages/core/api/schemas.ts`, `packages/core/api/client.ts`, `packages/core/types/index.ts` | Highest-churn shared API surface | Resolve semantically, keep both sides' additions, then `pnpm typecheck` and the schema tests. |
| `server/cmd/server/router.go`, `server/internal/handler/*.go`, `server/internal/daemon/daemon.go` | Hot backend routes and daemon behavior | Resolve semantically; keep custom routes registered alongside upstream's; regenerate sqlc and run `make test`. |
| `packages/views/**` (especially `issues/components/issue-detail.tsx`), locale JSON files under `packages/views/locales/` and mobile i18n | Very high churn; both sides add keys or props | Keep the union of keys/props. Validate every JSON file parses and that all locales have the same key set. |
| `server/migrations/*.sql` | Sequential numeric prefix | Never renumber upstream migrations. Renumber only the fork's own unmerged migration to the current highest prefix + 1, run `node scripts/check-migration-numbers.mjs --head <sha>`, and regenerate sqlc. |
| `AGENTS.md`, `CLAUDE.md`, `apps/docs/content/docs/developers/conventions*.mdx` | Instruction docs upstream edits constantly | Take upstream's text wholesale, then re-append the fork section at the end of `AGENTS.md`. `CLAUDE.md` is daemon-managed: discard local changes before syncing (see step 0). |
| `.github/workflows/**`, `.github/ci-paths.json`, `Makefile`, root `package.json`, `pnpm-workspace.yaml`, `turbo.json` | Build and CI configuration | Take upstream's version, then re-apply fork changes hunk by hunk. Never resolve by editing the workflow to "make it pass"; fix the change itself. |
| `skills-lock.json` | Pinned upstream skills | Take upstream unless the fork deliberately pins a custom skill, in which case record it in the inventory. |

General protocol:

1. Resolve on the sync branch, one file at a time, keeping the upstream structure and inserting the fork change into it.
2. After staging each resolution, inspect it: `git diff --cached upstream/main -- <file>` must show only the intended fork delta.
3. If a conflict cannot be resolved confidently, abort, tag the branch, and ask before discarding anything.

## Fork delta inventory

This is the source of truth for "what must survive a sync". Add a row in the same PR that introduces a fork change; remove it in the PR that retires one. After every sync, `git log --oneline upstream/main..main` and `git diff --stat upstream/main..main` must touch only these areas.

| Area | Files | Purpose | Owner |
| --- | --- | --- | --- |
| Ops docs | `docs/upstream-sync.md`, `AGENTS.md` (Fork Workflow section) | This procedure | Neoli |

At the time this document was written `main` had no code customizations (it matched upstream at `1845e9b41`); this procedure is the first entry in the inventory.

## Sync log

| Date | Upstream SHA / tag | Result | Notes |
| --- | --- | --- | --- |
| 2026-12-03 | `1845e9b41` | Baseline | Fork main equaled upstream; remotes normalized to `origin` = fork, `upstream` = multica-ai. |

## Recovery

- Merge in progress, want to restart: `git merge --abort` (or `git reset --hard sync/pre-<date>` after committing).
- A fork change went missing: `git log --all --oneline -S '<distinctive string>'`, or `git reflog` on the sync branch, or compare against `sync/pre-<date>`.
- Wrong history was pushed to `main`: revert the merge commit with a new PR; do not force-push `main`. If a squash is the cause, re-merge upstream from a fresh branch off the correct base.
- Upstream force-pushed its `main`: re-fetch with `git fetch upstream --prune`, and if the merge base is now unreachable, merge the new tip on a fresh sync branch. The sync tag still holds the old state.

## Fork operational notes

- Protect `main` in the fork's settings: require a pull request and block force-pushes. The procedure then cannot silently drift.
- Enable merge commits in the fork's repository settings: sync PRs need them, feature PRs may still be squash-merged.
- GitHub Actions on the fork run from upstream's workflow files. CI triggers on pushes and PRs targeting `main`; feature branches get checks through their PR. Release and promote workflows may require upstream-owned secrets — disable those workflows in the fork's Actions settings rather than editing the YAML, so syncing does not have to reconcile them.
- Do not create a fork-local tag that looks like an upstream release tag (`v*`); use `sync/pre-*` for sync rollback points.
