# DB-backed agent runner

PostgreSQL is the durable workflow source of truth. New and reclaimed work is
run through bounded `finite_steps`; historical `legacy_pm` rows remain readable
in PostgreSQL but no active service starts or recovers them.

Go commands and packages:

- `sushisoup launcher`: claims a `status:ready` issue with no DB row or a DB `ready`
  row, prepares/reuses the issue worktree, and
  enqueues a finite planning step.
- `sushisoup pm-step-service`: bounded planning, Engineer handoff,
  allowlisted review selection, triage, and PR preparation with process/effect
  fencing.
- `internal/herdr`: the sole dedicated-session terminal boundary for Engineer
  creation, identity verification, and bounded assignment/follow-up delivery.
- `sushisoup engineer-result`: the sole app-owned Engineer result boundary. It accepts
  a typed, assignment-fenced candidate/blocker/failure/uncertainty and records
  durable verification evidence.
- `sushisoup review-service`: noninteractive review execution and DB-authoritative
  result publication.
- `sushisoup pr-watcher --once`: observes PR/CI/review reality and writes DB facts.
- `sushisoup issue-label-projector`: the sole GitHub issue-label mutation owner. It projects
  lifecycle plus independent attention facts from current DB rows.
- `sushisoup mark-blocked` / `sushisoup mark-pr-open`: DB transitions; neither writes labels.
- `sushisoup record-ci-failure-classification`: head-bound CI decisions.
- `sushisoup model-settings` / `sushisoup provision-labels`: owner configuration commands.

An accepted candidate is evidence, not a second lifecycle engine. Candidate
acceptance and review-selection enqueue commit together; selection and creation
of the existing noninteractive review execution also commit together. Direct
Engineer invocation of `sushisoup review-service enqueue`, `watchdog`, persistent PM
prompts, the PM review gate/archive, and the local review reset CLI are absent
from the production path.

Run tests from the repository root:

```sh
mise -C app run test
```

Engineers use the absolute checkout reserved for their run under `.worktrees/`.
Each finite run owns one Herdr worktree workspace.
`SUSHISOUP_HERDR_SESSION` defaults to `sushisoup`;
all calls explicitly select the persisted session. See the dedicated server
plist and isolated config in `examples/`, and the detection canary in
[the operator guide](../docs/sushisoup.md). The server is an operator prerequisite,
never a startup gate for reconciliation. Historical terminal/reviewer records
remain read-only; `tmux_window` remains the deterministic `{repo}-{issue}` display
label required by the existing schema, with no terminal targeting role.
