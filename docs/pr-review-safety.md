# PR review scope and delivery safety

PR-comment automatic repair remains **one round per run**. The local pre-PR
review allowance remains five; it is a different budget. Validation does not
spend a repair round and must not implement fixes before the watcher authorizes
the round. Exhausting the round does not make a real unresolved defect safe to
merge.

Review comments, including AI comments, are proposals. The PM must first read
the current issue contract, acceptance criteria, non-goals, accepted deferrals,
and earlier dispositions. A must-fix needs a demonstrated contract violation or
a reachable correctness/security regression and evidence of trigger and impact.
Generic cleanup, speculative hardening, and broader improvements may be valid
but optional even when the reviewer did not label them optional. Optional and
invalid comments require factual rejection evidence, not code changes; existing
DB/GitHub reply and resolved-thread checks still apply.

## Delivery receipt

The watcher uses its existing guarded `fixing` transition before sending a PM
prompt. `agent_runs.metadata.pr_watcher_delivery` records the kind, keys, PR,
observed HEAD, orchestration generation, and delivery state:

- `pending`: committed before invoking the transport; not permission to retry.
- `not_attempted`: transport proved no payload was sent; existing retry policy
  applies (validation remains retryable; existing repair/delivery budgets are
  not reset).
- `delivered`: transport acknowledged submission and watcher bookkeeping
  committed. This is not proof of implementation/review completion.
- `uncertain`: possible submission; no automatic replay.

An exception after submission, a watcher crash, or a failed post-send DB write
cannot leave a fresh retryable dispatch. Ordinary polling excludes `fixing` and
`blocked`; even an explicit re-arm is held if the receipt is still pending or
uncertain. A merged PR may still become done without another prompt.

Recovery requires inspecting the identified PM pane/session and any Engineer
writer, matching the receipt's PR/HEAD/keys, and obtaining evidence whether the
prompt was accepted and whether work is active. Keep the receipt while uncertain;
neither a changed label, a new HEAD, nor elapsed time proves non-delivery.
An operator may explicitly reconcile the receipt through the existing DB owner
after recording that evidence, then use the existing re-arm path. Do not clear
budgets, invent completion, or blindly resend. No automatic recovery CLI or new
execution backend is introduced here.

## Independent concerns and future agents

GitHub API quotas and which webhook events start an AI review do not depend on
the repair-round cap. A repair push still needs current-HEAD verification; it
does not require an unlimited stream of new AI suggestions. This change does
not add `synchronize` to the AI-review workflow or change polling intervals.

For future Engineer backends, keep run identity, generation, execution ownership,
candidate evidence, and state transitions in sushisoup. Adapt each provider's CLI/API
to that boundary. The existing `app.review_process` already supports Codex and
Claude analytical CLI invocations; reuse that transport owner where appropriate,
but do not mistake read-only reviewer support for a completed Engineer backend.
Codex App Server is an optional Codex-specific adapter for bidirectional sessions,
not a vendor-neutral control plane. Backend migration is intentionally deferred.

## Verification (2026-09-16)

The final implementation passed all 933 tests in 185.932 seconds, including the
disposable-PostgreSQL stale-snapshot/receipt test. Independent requirements,
correctness, and security review was followed by serial scope triage; the one
accepted atomic-claim finding was fixed and independently rechecked clean.
No production pane or production database was used to test uncertain delivery.
