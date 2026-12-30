// Package basesync is the single owner of git history operations in an issue
// worktree. It brings a feature branch up to date after its base moved.
//
// Diagnose before deciding. GitHub's mergeable=CONFLICTING is a reason to look,
// and a prepared worktree's cached origin/<base> ref can be older than the
// remote: before fetching, a behind and conflicting branch can report as 0
// behind and clean. Diagnose fetches first and reports whether the cached ref
// was stale.
//
// Recovery merges the PR's own base branch (baseRefName, not necessarily the
// repository default branch) into the run's recorded feature branch. A merge only appends, so the branch
// publishes with a plain push: never a rebase, a force push, or a write to any
// other branch. Every mutating step takes the feature branch as an explicit
// --branch and refuses when the worktree is on anything else. That guard fails
// closed: an empty branch is an error, and the repository default branch is
// refused even when the caller names it. A mutating step resolves the current
// symbolic HEAD from the selected remote, never only the clone-local tracking
// ref, and refuses if that lookup cannot establish exactly one valid branch.
// RepoConfig.default_branch names the managed checkout and stays protected, but
// it may differ from GitHub's default and is never a substitute when
// <remote>/HEAD is unavailable.
//
// Branch and remote operands are validated before they reach git argv. A name
// beginning with "-" is read by git as an option, and --upload-pack=<program>
// in ref position makes git fetch execute that program; git check-ref-format
// accepts such a name, so the leading-dash rejection is the defence. A branch
// beginning with "+" is rejected because git treats it as the force marker in a
// push refspec. Path lists are read with -z and split on NUL, because git
// C-quotes any path holding a tab, newline or quote and a quoted string misses
// every membership test the overwrite and overlap checks rely on.
//
// Uncommitted work is preserved. Dirty files are snapshotted under
// tmp/base-sync/ before the merge. Every state git would refuse the merge from
// (a staged index, uncommitted work under the incoming changes, an already-open
// merge) is detected first and returned as a refused outcome naming the paths
// and the way out. Ignored files get the same protection: git status does not
// report them and git overwrites one when the base starts tracking that path,
// so an incoming change onto a locally existing untracked path is copied aside
// and refused. No reset --hard, no checkout --, and no git stash, whose stack
// is shared with every other worktree on the machine.
//
// Every git subprocess is bounded and owns a process group. If a merge times
// out or loses its execution channel, the whole group is stopped before HEAD,
// MERGE_HEAD, unmerged paths and index/worktree changes are reconciled into a
// merged, conflicted, interrupted, or refused outcome. A timeout never means
// nothing happened, and an uncertain state is never retried or pushed blindly.
//
// The package decides nothing semantic. It hands back the conflicting files and
// their conflict sections for the PM to resolve or escalate.
//
// The PR watcher resolves conflict hand-off worktrees from the single
// RepoConfig snapshot loaded by main. Its durable conflict episode identity is
// PR number + head SHA + baseRefName, so retargeting a same-head PR produces
// fresh commands for the changed base.
package basesync
