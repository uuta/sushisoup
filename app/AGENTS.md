# app

Local DB-backed agent runner. These are the invariants a change must keep.
Operator procedures (deployment, recovery, monitors, the Engineer terminal) are
in `docs/sushisoup.md`; the review contract is in `docs/noninteractive-reviews.md`;
schema and migration notes are in `app/db/README.md`.

## State

- PostgreSQL is the durable workflow truth (`agent_runs`, `engineer_submissions`,
  `review_executions`, `pm_step_executions`). GitHub issues supply the implementation contract and the label-based queue.
  Only the label projector writes workflow status labels.
- Only the launcher creates the initial `agent_runs` row. A label claim inserts
  `claimed` only for an issue with no run. `sushisoup run` inserts `ready`
  without a lease, once per issue and base. Both reserve branch and worktree
  names under the issue lock and leave existing rows untouched. The launcher claims a durable `ready` row by
  run ID using its recorded base, branch, and worktree.
- Before acting on a row, verify external reality from GitHub, the stored Herdr
  Engineer identity, and git worktrees/branches.
- `agent_runs.status` holds only the coarse workflow states: `ready`, `claimed`,
  `pm_started`, `engineering`, `reviewing`, `fixing`, `pr_open`, `pr_watching`,
  `ready_to_merge`, `blocked`, `done`, `cancelled`.
- Do not put issue-internal checkpoints in `agent_runs.status`, and do not
  invent a parallel Markdown/YAML state file.
- Write new information to `run_events`; do not add new keys to `metadata`.
- The `run_enqueued` event identifies runs started by `sushisoup run`.
- For new per-run records, add event kinds to `run_events`; do not add tables
  or migrations.
- Document manual repair history in Issue comments, never in the DB.
- `metadata` holds short status and pointers. Long output, screenshots and full
  review bodies belong in issue/PR comments, CI logs, or the review export.
- A blocked run returns to `ready` only by an explicit DB transition after the
  block and any uncertain external effects were investigated (`sushisoup resume`).
  A residual Markdown preview failure can resume the same PR preparation in
  `reviewing` after confirming all filings and the absence of a PR writer.
  A GitHub label never authorizes a reclaim of a run that did work.

## Transitions

- New claims are pinned to `orchestration_mode = finite_steps` and the
  `noninteractive` reviewer backend. Reclaim preserves the pinned mode.
- Planning, review selection, fix handoff and PR preparation are bounded
  `pm_step_executions` with explicit DB input/output, process identity, deadline
  and effect fencing. Triage is a deterministic projection of the applied review
  `next_step` with no model process.
- Only `sushisoup engineer-result`, for the acknowledged current assignment, records
  Engineer work. Comments, terminal text and Herdr state record no transition.
- Review results are published in PostgreSQL by the runner.
  `tmp/review-result.json` is a rebuildable export with status `clean`,
  `fix_required`, or `blocked`; local gate/archive/reset files never authorize a
  transition.
- `sushisoup mark-pr-open` requires an applied result for the exact reviewed
  HEAD. A `clean` result qualifies. A Final Review with `fix_required` qualifies
  only after the same generation's rewrite and one post-rewrite fix, with every
  remaining must-fix finding durably filed as a `release-blocker` issue.
- Local pre-PR review allows up to three repair rounds. Round 1 uses the
  existing Engineer. From Round 2, the first accepted code finding in lines
  added since the first reviewed submission can trigger one base-tree rewrite
  per generation. The rewrite consumes a repair round. Run an initial
  Confirming Review on the rewrite and allow at most one remaining patch and
  Final Review. Verification blocks never authorize PR opening.
- `internal/reviewprotocol` is the sole classifier/profile owner. Uncertainty
  selects `standard/v1`. Must-fix findings need evidence: violated expectation,
  reachable conditions, concrete impact, and why this candidate must address it.
  Optional findings neither block nor consume repair budget.

## Fencing and retries

- Every external effect is checked against the current claim generation, HEAD,
  base, and runner/machine identity. Stale, superseded or mismatched writers are
  rejected.
- An uncertain write is never replayed automatically: a timed-out prompt
  submit, an unconfirmed Slack delivery, an uncertain writer process. It blocks
  for human inspection instead.
- Automatic retry happens once, and only when the failure provably precedes
  process startup (no recorded PID, no pending effect, current generation and
  owner, unfinished run). The retry copies the original input and recorded
  policy exactly. The qualifying codes are listed in `docs/sushisoup.md`.
- A final review manager rejected with `invalid_final_result` retries once with identical inputs and recorded policy under the same execution/HEAD/request/generation/deadline fences, only with more than two seconds remaining.
- A confirmed-dead read-only review attempt may retry once under the same
  execution/HEAD/request/generation/deadline fences.

## Legacy rows

`legacy_pm` rows, tmux reviewer rows and their metadata are readable audit
history. No service starts, resumes, delivers to, adopts or recovers them.
`tmux_window` is a display label and `pm_pane` is audit-only; never derive a
terminal target from either.

## Git in issue worktrees

- `internal/basesync` is the single owner of history operations in an issue
  worktree; its package documentation holds the rules.
- A moved base is the run's own problem. Recovery merges the PR's own base
  branch into the run's recorded feature branch. Never rebase, force push, `reset --hard`,
  `checkout --`, or `git stash`, and never write to another branch.
- During active work, uncommitted and ignored local files are preserved.
- After PR merge, the watcher deletes eligible completed worktrees and local
  branches. Save information worth keeping in the DB through existing commands
  or in commits; files left only in `tmp/` do not survive cleanup.
- Never commit review results, comments or execution records, including
  `tmp/review-result.json`, `tmp/review-executions/` and
  `tmp/pm-step-executions/`. PostgreSQL holds their authoritative records.
- Write executed verification commands and their outcomes directly in the PR
  body inside `<details><summary>Verification evidence</summary>…</details>`.
  A pointer to a `tmp/` file alone is insufficient. Keep the Supervisor and
  residual review sections outside the drawer.
- `basesync` decides nothing semantic. The PM resolves conflicts when the issue
  contract determines the result, and otherwise escalates with the exact
  decision needed. After a resolution, re-run local verification and re-review
  the diff before pushing.

## CI failures

- Use GitHub's required-check subset when available; when it exposes none,
  treat all rollup checks as required.
- Record every terminal failure in `required_check_failures` before changing
  workflow state. Pending checks stay passive.
- Classifications are `valid_must_fix`, `retryable_external`,
  `needs_user_judgment`, and `obsolete`. CI spends `ci_fix_attempts` and
  `ci_retry_attempts`, never `pr_review_fix_rounds`. Old-head records become
  obsolete without spending either.
- After conflict recovery changes the head, fetch and evaluate required checks
  again.

## Engineer terminal

- `internal/herdr` is the sole Herdr CLI/socket/parser boundary.
- Prompt submission requires idle/done with a matched manifest rule or the
  documented `agy` idle footer evidence. Other idle fallbacks and working,
  blocked and unknown states send nothing.
- Close only workspaces proven to belong to this runner/machine's finished run
  or current authorized rewrite. A rewrite requires confirmed closed or absent
  state before clearing the old binding and starting a fresh Engineer with the
  recorded policy. Leave unmatched manual workspaces alone. The subsequent done-only worktree
  sweep verifies GitHub merge, HEAD, clean git state, closed/absent Herdr state
  and registered paths before deleting through `internal/worktree`.

## Model settings

- The Go review policy owns lens names and the Go model-settings defaults own
  the default role map. Do not seed overrides. Engineer, PM and review roles
  support codex, claude, opencode and agy. The owner logs in
  via `agy` and selects a model with `sushisoup model-settings set pm agy gemini-4-carbon high`
  or the picker. Engineer terminals also require `herdr integration install antigravity-cli`.
  Fixed-effort models use `default`.
- Schema version 37 supports `sakana` for PM and all review roles on Linux.
  Engineer cannot use it. Schema version 38 adds `pm.challenger` with the PM
  engine choices. Its built-in default is `claude/claude-opus-5-5/medium`,
  already seeded in `model_catalog`. To opt out of competition, set
  `pm.challenger` to match the active `pm` engine and model. For the default
  primary, run `sushisoup model-settings set pm.challenger codex gpt-6.1-sol low`.
  The owner logs in through Sakana and runs it once to
  populate `$HOME/.sakana/models.json`. Discovery and execution use
  `$HOME/.sakana`. Custom `SAKANA_HOME` is unsupported. Sakana efforts are
  `high` and `xhigh`.
- Resolve settings once, into a persisted generation/HEAD-bound snapshot.
  Retries, re-armed startup, assignments and watcher handoffs use the recorded
  policy; never reread live settings for a prepared candidate, and never
  validate historical models against today's catalog. Historical NULL settings
  use pinned defaults.
- Never trust Engineer-writable files for policy or eligibility. Unanchored
  existing artifacts fail closed.
- `internal/reviewprocess` is the provider seam. Headless Claude, opencode, agy, and
  their descendants require macOS `sandbox-exec` or Linux system `unshare` and `bwrap`.
  Linux checks the effective mounts before process startup and PID recording.
  It mounts the host filesystem read-only, creates scratch in a private
  `/tmp`, and masks the runner's private environment file.
  On macOS, Claude can write to scratch, `/dev/null`,
  `/private/tmp/claude-<uid>`, and exact `/private/tmp/claude-<lowercase-hex>-cwd`
  tracking files. On both hosts, opencode can write to scratch and its three
  data/state/cache directories. It uses
  `run --standalone --format json --archived --agent sushisoup-review` with a
  scratch configuration defining a read-only agent and disables project configuration.
  `agy` uses stream-json, with the CLI's terminal sandbox disabled under OS
  confinement. On macOS its only write permissions are scratch, `/dev/null`,
  `/dev/ptmx`, and numbered `/dev/ttys*` devices. macOS rejects scratch inside
  the worktree or `~/.gemini`. It runs `agy` as the runner user and enforces
  filesystem write isolation. Linux alone masks the runner environment file.
  On Linux its PTY uses private `/dev` and it gets zero writable host mounts.
  Its CLI log goes to scratch.
  Sakana also gets zero writable host mounts on Linux. It uses CLI read-only
  permissions, disables tool networking and web search, and sets
  `SAKANA_MIDDLEWARE=0` to disable project middleware. macOS fails closed
  before starting Sakana.
  Finite planning competition puts every provider in an OS filesystem sandbox
  that masks unrelated provider credentials. Codex retains its native read-only
  command sandbox with command networking disabled. Candidate data stays out
  of provider logs and worktree files. Record the first process
  identity, fence each later prompt against current ownership, and require
  all three usage records before committing synthesis and its run event.
  Sandbox unavailability fails closed.
- Accepted Supervisor findings about Claude go in `app/provider_tips/claude.txt`
  through a fix commit.

## Engineer limits

- Never probe real model CLIs or migrate the live DB as Engineer. Use fake CLIs
  and fixtures for `agy`, `sakana`, and Herdr verification.
- `main` is production: the launcher self-updates from it. Live gates named by
  an issue (canary, live run, migration from the PR head) are Supervisor work
  and are not waived by passing local tests.

## Issue granularity

- Prefer coarse, agent-ready implementation issues when the issue contract is
  strong enough: scope, out-of-scope, done-when, not-done-if, blockers, and
  required blackbox/runtime verification.
- Treat issue-internal phases as review/checkpoint gates, not automatically as
  separate GitHub sub-issues.
- Do not create implementation issues whose main purpose is policy
  clarification, specification reconciliation, or deciding what to do. Fix the
  parent issue contract first.
