# Noninteractive review contract

`sushisoup review-service` is the sole reviewer executor. Engineers do not enqueue it
directly. An assignment-fenced `sushisoup engineer-result` candidate atomically queues
a finite PM selection. The executor remains `noninteractive`/`v1`; its profiles
are `standard/v1` and candidate-gated `lightweight/v1`. Historical `{}` selections
retain their original standard graph. Applying an immutable selection atomically creates
one review execution bound to the candidate, request hash, and submitted HEAD.
It also binds each execution to the run and generation; process identity,
deadline, retry classification, artifacts, and canonical results are persisted
through `review_executions` and normalized review tables.

## Review depth and model policy

`app.review_profiles` owns the single pure classifier and two versioned profile
graphs. Standard retains requirements/correctness/security, at most two
evidence-gated optional specialists, and the existing serial manager with its
default model settings. Lightweight defaults to **Sol low combined review → Sol
medium serial manager**, with no optional routing calls. Both use the same
executor, result protocol, recovery, budgets, and exact-reviewed-HEAD PR gate.
Astra is forbidden in either profile or any fallback.

Eligibility examines both committed cumulative and repair diffs: at most 3
files, 80 added-plus-deleted lines, and 16 KiB of complete textual diff in each.
These bounds alone do not authorize lightweight review. v1 permits inspectable
source/text files, including small behavior-changing implementations, to reach
the existing finite PM selection. It does not blanket-approve Markdown, tests,
or small runtime-code changes. Recognized operational directives, uninspectable context,
unusual paths, binary/symlink/submodule/rename/copy/mode changes, sensitive
domains and control-plane/operational content remain standard. Context inspection
is bounded to 64 KiB per blob; unsupported cases conservatively use standard.
There is no path-enrollment list, extra classifier model, universal static
analysis engine, or plugin/policy framework. Keyword exclusions are conservative
hard guards, not a proof of semantic safety.

An Engineer cannot supply eligibility or model settings. Trusted candidate
preparation captures the actual Git content and freezes eligible specifications
in the DB input, alongside bounded cumulative/repair source snapshots. The
existing finite step defaults to standard. It may choose lightweight only after
checking the actual changed behavior/relevant callers for low risk and matching
required contract evidence to applicable submitted results. Missing evidence,
sensitive effects missed by keywords, unknown effects or specialist needs select
standard; an Engineer report alone cannot authorize lightweight. The PM records
its justification in its existing summary, without another call or lifecycle.
A lineage that already used or required standard remains standard.
`workflow_configuration` stores the full chosen engine/model/effort/graph, not
only its name. Policy changes affect future inputs, not a persisted invocation.
The worker reconstructs its immutable `request.json` from the selection; a
conflicting local artifact fails closed. Legacy inputs remain readable, while
unsupported versions do not silently downgrade. A later escalation requires a
fresh, assignment-fenced candidate/invocation through the existing handoff;
never overwrite a selection, result, or uncertain attempt.

## Finding admission

Both profiles use the same must-fix threshold. In existing finding/disposition
reason fields, reviewers and the authoritative manager must establish the
violated expectation, reachable conditions, concrete impact, and why this
candidate must address the defect. The manager independently checks contract,
source and evidence; reviewer confidence, consensus, severity, and easy fix cost
are not sufficient. A code-grounded causal explanation is evidence; not every
security or concurrency issue needs an executable reproduction.

An AC failure or reachable in-scope regression remains must-fix at medium
severity. Useful nonessential work is optional; unsupported/style/future-proofing
requests may be rejected. Missing required evidence remains a verification gap
using the existing bounded handoff, not speculative implementation or a clean
result. Prior dispositions remain authoritative context. Optional findings alone
neither block nor consume repair budget. Follow-up Issue drafting/creation (#87)
and the independent CTO-advisor experiment are not implemented here.

## External verification requirements

New lens and manager results include `unverifiable_external`, a list of concrete
requirement strings for unavailable external state: the PR's CI results, timing
or ordering, deployments, stores, and external services. Checks explicitly
Supervisor-owned or marked “do not block review on this” also belong here.
Review-time trusted normalization preserves distinct criteria across lenses.
These items alone do not block local review or spend verification repair rounds;
accepted must-fix findings still require fixes, and missing locally producible
tests, hashes or worktree evidence still blocks. Product/permission semantics
and accepted dispositions remain authoritative.

Apply additive migration 017 with the review/PM/notification workers. The nullable
review-result column preserves old documents without changing their statuses or
artifact hashes. The existing candidate-bound review-to-triage-to-child input
carries the list alongside submission evidence. PR preparation includes every
criterion with the consumer “Supervisor/human verifies these items before merge.”
The PR body records executed commands and paired outcomes directly inside
`<details><summary>Verification evidence</summary>…</details>`. A `tmp/` pointer
by itself does not record verification. The Supervisor criteria and residual
review issue links follow the drawer at top level.
The existing ready-to-merge notification reads the same authoritative review list.
Required CI pass/fail remains the deterministic PR-watcher gate; non-binary facts
remain human verification, and automatic merge policy is unchanged.

## Rollout and verification

Apply additive migration 015 before new candidate writers. It reuses the
existing selection columns and immutability trigger, without rewriting old rows.
Upgrade candidate, finite-step and review workers together: an older worker
cannot execute the new profile selection/configuration. Do not restart a live
writer or replay an applying effect merely to deploy. Validate in an isolated
canary launch configuration when other runs are active; preserve their identities,
processes and budgets. Rollback must first drain or explicitly stop new-profile
work; dropping the constraint does not make old code understand those requests.

Exercise eligible and forced-standard candidates through the real launch path,
record candidate/selection/execution identities and exact HEADs, and compare
`model_call_count` and stage/total runtime from `metrics.json`. Keep observed
unjustified must-fix findings or missed defects alongside performance results.
Pure unit or mocked model outputs are not evidence of judgment quality.

## Immutable input and recovery

The candidate preparation path binds the exact committed diff. Diffs up to 256 KiB remain
byte-for-byte inline in `request.diff`. Larger diffs are written once as
`tmp/review-executions/<execution-id>/full.diff`; `request.diff` then contains
a compact `review-diff-artifact/v1` manifest with the review base/head, relative
artifact path, SHA-256, byte count, and bounded `--stat`/`--name-status`
summaries. Every lens is instructed to inspect that exact artifact and current
source read-only. Missing, non-regular, size-mismatched, or hash-mismatched
artifacts fail before any lens starts. The locked publication path re-reads the
request, verifies its stored digest, and revalidates the same full-diff identity
immediately before result persistence/export/completion. This also applies when
recovering an already-publishing execution, so replacement during review or a
restart fails closed. Re-enqueueing the same request ID accepts only
byte-identical request and diff artifacts.

A review retry reuses a prior lens or routing result only when its bytes match
the completed-call SHA-256 recorded for that attempt in the execution's DB events.
Routing reuse also requires every floor lens to have reused its saved result.

`metrics.json` reports `reviewed_diff_bytes` for the exact full diff regardless
of transport, `diff_transport` (`inline` or `artifact`), `diff_prompt_bytes`,
and, for artifact transport, its relative path and SHA-256. Thus prompt size is
not reported as reviewed diff coverage.

The finite PM-step service consumes a completed current result transactionally.
It never infers completion from a terminal or local file and never invokes a
persistent PM. `tmp/review-result.json` is a non-authoritative export.

Follow-up requests include up to five validated, disposition-bearing reviews
from the same issue, including the original findings and reasons for rejection
or optional deferral. Intervening verification-only rounds do not erase those
decisions. This DB history is context, not a replacement for the current review:
reopening a deferred finding requires concrete new evidence, a regression, or a
major missed defect, with an explanation of what changed. A changed issue
contract is captured by a fresh claim generation; existing request/result
documents remain immutable.

Local review spends at most three repair rounds. Follow-up review application
records the diff from the generation's first reviewed submission to the
current HEAD in `run_events`, including whether accepted must-fix locations
overlap added lines. A code finding in those lines can trigger one append-only
base-tree rewrite per generation. The runner keeps growth evidence out of
review prompts.

A Confirming Review uses `initial` mode and the restore commit as its
reviewed-from SHA, with an empty history from the discarded attempt and the
`standard/v1` profile. If the budget allows, one ordinary fix leads to a
`follow_up` Final Review from the rewritten candidate. A clean review can
open a PR. A Final Review with remaining code findings can open a PR after
every finding has a durable `release-blocker` issue and a link in the PR body.
Verification blocks and exhausted ordinary repair budgets block the run.

Execution outcomes distinguish completed, stale, retryable,
verification-required, human-attention, and uncertain-writer states. Only a
confirmed-dead read-only transient attempt may use the bounded retry. The final
manager also retries once per execution on `invalid_final_result`, using the same
lens results, recorded policy, HEAD, request, generation and deadline, with more
than two seconds remaining. The retry appends one line to the prepared prompt
with the quoted validation error or `invalid_final_result` if decoding failed.
Lenses and optional routing do not use this format retry. A second invalid
result retains the existing failure and blocking behavior, including must-fix
details from that second result.
Execution events retain the first failure and `manager_format_retry`; model usage
records distinguish the `manager` and `manager-format-retry` calls. Stale work
returns to engineering; uncertainty blocks with a concrete reason and is never
replayed automatically.

Typical commands:

```sh
sushisoup engineer-result --run <run-uuid> \
  --step <assignment-uuid> --generation <generation-uuid> \
  --base-sha <assignment-base> --head-sha "$(git rev-parse HEAD)" \
  --result-kind candidate \
  --verification-evidence '{"commands":["mise -C app run test"],"outcomes":["passed"]}'
sushisoup review-service status --run <run-uuid>
sushisoup review-service serve --config app/config/repositories.yml \
  --lock-file app/state/review-service.lock --once
```

`--repo owner/name --issue 66` also works when the issue has exactly one run.

Queued/running selection, completed selection awaiting dispatch, queued/running
review, published-but-unconsumed review, and completed-but-unrouted review are
recovered by their existing PostgreSQL owners. Dedupe keys prevent reselection
or duplicate review creation; an uncertain writer is never replayed. Review
completion is handed to the next finite DB step. No direct review-enqueue CLI,
watchdog, gate archive, reset CLI, or tmux reviewer recovery is part of the
production flow.

## Selectable model settings (migration 019)

The owner can change future role executions without a service restart:

```sh
sushisoup model-settings show --json
sushisoup model-settings set pm claude opus max
sushisoup model-settings set engineer codex gpt-6.2-sol medium
sushisoup model-settings reset pm
sushisoup model-settings catalog-add codex example-model low medium high
sushisoup model-settings catalog-remove codex example-model
```

Run `sushisoup model-settings` without arguments in a terminal to open the interactive
role table. Use ↑/↓ and Enter to open a role; `*` marks an override. Type to
filter the combined `engine / model` list, press Enter to select a model, then
select one of its supported efforts to save and return to the table. Esc goes
back one screen without saving. Choose **Reset to default** at the start of the model
list to remove the override. Press `q` or Esc at the role table to exit.
Press Alt+← or Alt+→ to read long names on the model and effort screens.
If an engine’s list is unavailable, a message is shown and the other engines
remain selectable. Save errors appear on the role table. Both stdin and stdout
must be terminals; nonterminal use still requires a subcommand.

After applying migration 033, the owner can select opencode for future
Engineer terminals. Migration 034 also permits PM and review roles:

```sh
opencode auth login
herdr integration install opencode
sushisoup model-settings set engineer opencode anthropic/claude-haiku-5-5 high
sushisoup model-settings set pm opencode anthropic/claude-haiku-5-5 high
sushisoup model-settings set review.standard.requirements opencode anthropic/claude-haiku-5-5 high
```

`set` uses an existing catalog selection without calling the CLI for Codex,
Claude, opencode, and agy. Otherwise it
checks the engine's current model and effort list,
then registers the selection and sets the role atomically; `catalog-add` is not
required. Codex uses `codex debug models` (visible models only). Claude uses a
prompt-free initialization request and exposes aliases such as `opus` and
`sonnet`, excluding `default`. Existing catalog names such as `claude-opus-5-5`
remain selectable. Opencode uses `opencode api GET /api/model` and the returned
variants. Empty opencode responses retry up to three attempts, one second apart.
Unlisted selections and failed list retrieval leave settings and catalog unchanged.
`catalog-add` and `catalog-remove` remain available for manual management. No
opencode catalog rows or overrides are seeded; the default Engineer is unchanged.
The runner starts `opencode --standalone --auto`, exporting `OPENCODE_CONFIG`
in the pane first. Its private temporary JSON file is outside the worktree and
`~/.config/opencode` and remains available while the Engineer runs. It disables
updates and sets `agents.build.model` to the recorded `provider/model#effort`;
auto-compaction uses opencode defaults. `--auto` allows permissions not explicitly
denied. Authentication stays with opencode; sushisoup stores no credentials.
Completed terminals' `/tmp/sushisoup-opencode-*.json` files can be removed after the
Engineer exits. Migration 033 rollback refuses incompatible opencode catalog or usage rows;
it never rewrites model settings or historical usage.

Migration 035 adds `agy` for Engineer. Schema version 36 extends eligibility
to PM, each standard lens and its manager, and the lightweight combined
reviewer and manager.
Start `agy` to log in, run `herdr integration install antigravity-cli`, then run
`sushisoup model-settings set engineer agy gemini-4-carbon high` or choose it
in the picker. Model discovery uses `agy models`. Use the base model name and
the listed effort for suffixed slugs. Fixed-effort models use `default`. See
[Antigravity CLI for Engineer](sushisoup.md#antigravity-cli-for-engineer).

Headless `agy` receives one `user` event on stdin with stream-json input and
output. It receives the schema through `--json-schema` and omits `--effort` for
`default`. Settings disable the CLI's terminal sandbox and allow file reading
and direct `git show`, `git diff`, `git log`, and `git status`. The prompt echoes
those restrictions and disallows wrappers, redirections, and compound commands
with other programs. Write, URL, and MCP tools are denied. Exactly one
successful `result` event must contain schema-valid `structured_output`.
Terminal usage reports fresh input separately from cache reads and includes
thinking tokens in output. Image lens defaults remain on Claude.

Migration 037 adds Linux-only `sakana` for PM and every standard and
lightweight review role. Engineer is excluded. Sakana uses
`$HOME/.sakana/models.json` for discovery and `$HOME/.sakana` for execution.
Custom `SAKANA_HOME` is unsupported. Log in through the CLI and run it once
to populate the cache. The picker and `set` require an enabled cached model
and offer `high` and `xhigh`.

Sakana reads the prompt and its call-specific JSON schema from stdin using
`sakana exec --json --permission-mode read-only --deny-network --no-web-search --model <model> --effort <effort> -`.
`SAKANA_MIDDLEWARE=0` disables project middleware. The runner uses the last
completed agent message, strips a trailing session-title pragma, and requires
exactly one `turn.completed` event. A `turn.failed` event is a provider
failure even when the CLI exits nonzero. Fresh input subtracts cached input
from total input, as with Codex.

Opencode PM, lens and manager calls use `opencode run --standalone --format json
--archived --agent sushisoup-review -m <provider/model>#<effort>` with stdin prompts.
The prompt includes the call's JSON schema and restricts shell use to git show,
diff, log and status. A per-call scratch `OPENCODE_CONFIG` defines the read-only
agent (read/grep/glob and those four git commands only), with
`OPENCODE_DISABLE_PROJECT_CONFIG=1` so Engineer-writable project configuration
cannot change permissions. The [filesystem sandbox](#headless-filesystem-sandbox)
encloses the standalone server and descendants. Both platforms allow writes to
`~/.local/share/opencode`, `~/.local/state/opencode`, and `~/.cache/opencode`.
On macOS the invocation's scratch directory is also writable on the host.
On Linux those three directories are the only writable host mounts, and
scratch and `TMPDIR` live inside the private `/tmp`. The final text must validate against
the call schema; exactly one stop step is required. Usage sums every finished
step, including reasoning in output. Defaults stay unchanged; image lenses
remain on Claude and opencode image support is not verified.

`show` exposes the catalog plus each role's code default, nullable override,
and effective triple. Roles are `engineer`, `pm` (all five STEP_KINDS),
`review.standard.<lens>` (names owned by LENS_POLICY),
`review.standard.manager`, `review.lightweight.combined`, and
`review.lightweight.manager`. Defaults retain today's policy: Engineer
Codex/gpt-6.1-sol/medium; PM and standard manager Codex/gpt-6.1-sol/low;
standard lenses use LENS_POLICY; lightweight combined uses Codex/gpt-6.1-sol/low
and its manager Codex/gpt-6.1-sol/medium. Missing overrides use code defaults;
019 seeds only catalog choices, never overrides. The seeded catalog contains
Codex/gpt-6.1-sol and Claude/claude-opus-5-5 with low/medium/high each.

DB constraints enforce valid roles, catalog membership,
and case-insensitive Astra rejection even for direct writes. Migration 034 down
refuses opencode PM/review overrides until those roles are reset or changed.
Migration 036 down applies the same rule to `agy` PM/review overrides.
Migration 037 enforces Sakana's role and effort limits for direct writes and
refuses rollback while Sakana catalog or usage rows exist. Used catalog
combinations cannot be removed until their overrides are reset or changed.
Historical snapshots do not reference the mutable catalog, so removing an
unused choice cannot invalidate past executions. `catalog-remove` accepts an
optional effort list; without one it removes every effort for that model.
Each command is transactional and reports sanitized errors without credentials.

PM insertion snapshots engine/model/effort in its single INSERT, including
candidate-created review_selection. Engineer terminal binding atomically
snapshots engineer_engine/engineer_model/engineer_effort before start. Startup
re-arming and all later assignment/PR watcher deliveries reuse that binding.
Historical NULL columns always mean Codex and the pinned code default for the
role, including queued PM steps and already-bound Engineers; they never resolve
live overrides. Review input preparation alone resolves settings into immutable
profile_options. Before publishing candidate.json, preparation commits the resolved
options and complete input digest in agent_runs.metadata.prepared_review_inputs,
keyed by execution ID and bound to run generation and HEAD. Interrupted pre-commit
recovery uses only that DB snapshot, verifies the rebuilt input digest and compares
immutable artifact bytes, without rereading live settings or catalog membership.
Engineer-writable files never authorize eligibility or model settings. Unanchored
pre-fix/precreated artifacts fail closed rather than being adopted or silently
replaced with current settings. Missing artifacts can be reconstructed from the
anchored policies only when the complete rebuilt input matches the original hash.
Committed submission replay remains DB-authoritative and bypasses preparation.
Selection freezes one complete specification in
review_workflow_selections.workflow_configuration. Retries reconstruct the
stored request. Historical requests lacking a profile keep the pinned standard
specification, and previously recorded gpt-6-sol specifications stay valid.
Validation checks shape/providers/non-empty strings/no Astra, not live catalog
membership. The existing Codex manager_high_risk medium effort override remains;
review_executions.events records each actual invocation's role, engine, model,
effort and attempt, including routing, final manager, and failure identity.

The future dashboard reads model_catalog, model_role_settings, the code defaults
from `show --json`, recorded pm_step_executions and agent_runs columns,
review_workflow_selections.workflow_configuration, and review_executions.events.
It writes only model_role_settings and model_catalog. There are no dashboard,
per-repository or per-PM-step-kind settings in this change.

Provider prompts append repository-controlled app/provider_tips/codex.txt,
claude.txt, opencode.txt, agy.txt, or sakana.txt. The agy tips apply to both
interactive Engineer prompts and headless PM and review prompts. Claude content must come from Supervisor findings
and enter through code review. Headless Codex remains read-only. Claude receives
the requested schema and Read/Grep/Glob plus Bash allowances only for git show,
git diff, git log and git status under permission-mode dontAsk. These argument
patterns complement kernel-enforced filesystem confinement.

### Finite planning competition

Finite `planning` uses competition when the effective `pm.challenger` and
`pm` differ in engine or model. The challenger defaults to
`claude/claude-opus-5-5/medium`, already seeded in `model_catalog`. To opt out,
set `pm.challenger` to match the active `pm` engine and model. With the default
primary, run `sushisoup model-settings set pm.challenger codex gpt-6.1-sol low`.
Matching engine and model uses one call regardless of effort. The launcher
snapshots the challenger for competition with the issue contract at enqueue time.
Each planner receives the same contract and read-only worktree independently.
The primary then synthesizes the smallest correct plan from both candidates.
Concrete unresolved product or permission decisions produce `human_attention`.

An Engineer handoff includes a `Proof Matrix:` with a fenced JSON array of
changed surfaces, behavioral procedures and assertions, and regression anchors.
For example, `http GET / => status is 200` exercises the root route. Each
regression anchor identifies an existing check or a base-versus-worktree
comparison. A test that only inspects source text supplies no behavioral proof.

Every competition call runs in the OS filesystem sandbox, which masks other
providers' state directories and supported credential symlink targets. Codex
keeps its native read-only sandbox for local commands, with command networking
disabled and provider transport available. On Linux, the outer sandbox allows
Codex to create the nested user namespace required by the command sandbox.
Codex and Opencode stage their own logins in invocation scratch. Opencode
writes its session state there. Candidate transcripts stay out of the worktree.
The runner preserves the first PID and process group and rechecks ownership
before sending later prompts. Completion requires all three token-usage records and commits the
synthesis result and the `planning_competition` run event together.

### Headless filesystem sandbox

On macOS, `/usr/bin/sandbox-exec` confines the provider and its descendants.
Claude can write to invocation-local scratch, `/dev/null`, its per-user
`/private/tmp/claude-<uid>` directory, and exactly matching
`/private/tmp/claude-<lowercase-hex>-cwd` tracking files. The last two paths
support Claude's Bash infrastructure. The runner obtains the uid from the OS.
Opencode can write to scratch and its three data/state/cache directories.
`agy` can write only to invocation scratch, `/dev/null`, `/dev/ptmx`, and devices
matching `^/dev/ttys[0-9]+$`. These device paths support its PTY-backed
`run_command` tool. `--log-file` points to `agy.log` in scratch. The runner
rejects a scratch path inside the worktree or `~/.gemini`, including paths
reached through symlinks. The macOS policy applies filesystem write isolation
under the runner's OS user, as with Claude and opencode. The sandboxed launcher
signals readiness before the runner records the PID, then waits for approval
to execute `agy`. The runner environment file is masked on Linux only.

On Linux, the runner uses system `unshare` and bubblewrap from `/usr/bin`
or `/bin`. It makes the mount namespace private before launching bubblewrap
so later host mounts cannot propagate into a running review. It mounts the
host filesystem read-only, creates a private
`/dev`, `/proc`, and per-call `/tmp`, and re-exposes required paths under
`/tmp` read-only. These include the worktree, linked Git metadata, the
resolved provider executable, executable search directories, and existing
`HOME` directories. Claude also gets read-only access to its existing
`CLAUDE_CONFIG_DIR` through a private path pinned to the verified directory.
A configured directory that is absent maps to an absent path under a private
read-only directory. The runner checks read and search access to an existing
directory in both namespaces and validates the declared path during launch approval.
A Claude result with API status 401 blocks planning or review with
`provider_sign_in_failed` without an automatic retry.
The runner rejects declared paths that resolve to the host `/tmp` root or
match its device and inode, including paths outside the private `/tmp`.
It hides inherited views of the host `/tmp` root and its files and directories.
Directory views get a private mount and file views are masked with `/dev/null`.
At launch, only explicitly approved mounts may expose objects from the host
`/tmp`.
Inaccessible search entries may precede a usable provider executable in
`PATH`.
Read-only paths re-exposed under the private `/tmp` use verified file
descriptors shared by the preflight and launch. Replacing a
source pathname cannot change the mounted object. Claude can create
its runtime files in the private `/tmp`. Bubblewrap creates a mode-0700 scratch
directory at `/tmp/sushisoup-<engine>-<random>` and sets the provider's `TMPDIR` to it.
Opencode receives its review configuration there. The host `TMPDIR` does not
affect this layout. `agy` uses the private `/dev` for its PTY. Both `agy` and
`sakana` get zero writable host mounts. Sakana may report a transcript
permission warning on stderr because the worktree is read-only. On macOS,
the runner returns `sakana_read_only_sandbox_unavailable` before starting the
CLI. The only writable host mounts are opencode's three resolved
data/state/cache directories, which must already exist.
Opencode resolves a relative `HOME` from the configured service directory
and receives the resulting absolute path. The authorization rejects paths
that traverse the review worktree, including symlink targets and paths that
later leave the worktree through `..`.
Linux masks the default runner environment file and the file selected by
`SUSHISOUP_ENV_FILE` in each mount layer that exposes them. The parent mount's
mask stays attached to the file if a nested directory moves after approval.
The service also records the identity of the file it read at startup and
passes that identity to the sandbox. If that file cannot be verified at its
recorded path or has another hard link, the provider refuses to start.
The runner also masks inherited bind mounts that expose the same file. If it
cannot verify one of those views, it refuses startup before recording a PID.
Relative environment-file paths are checked from both the service directory
and the worktree. The runner checks the normalized spelling and the path
obtained by resolving symlinks before applying `..`.
The runner tracks the files through open descriptors and recalculates their
mask paths after preflight, including new names visible through a parent mount.
After the launch namespace passes its first access checks, the shell sends its
effective mount table and waits for approval. The runner checks that propagation
is disabled, all views of tracked files are masked, and only approved mounts
are writable. It rejects mounts absent from both the parent snapshot and the
launch plan, including mounts on devices visible only to the child.
It verifies each opencode mount against its authorized backing
device and filesystem path in the service home. The writable roots cannot
overlap the worktree, its Git metadata, the provider executable, or a tracked
environment file, and cannot contain inherited submounts. Separate mounts
inside the worktree or its Git metadata and the effective mount covering each
protected root are checked by their backing paths as well. The runner also
rechecks host candidate paths, including files
that were absent at preflight. The shell then repeats its access checks, signals readiness, and starts
the provider. The runner records the PID after receiving readiness.
Bubblewrap joins the owned process group and dies with its parent. The model
and its descendants retain the runner's network access.

Linux validates bind sources and probes the effective mounts before the
model starts. The runner keeps the opencode directory descriptors through
preflight and launch. Both namespaces
check access to the working directory, linked Git metadata, executable, and
writable directories.
The runner records a PID only after the launch namespace passes those checks.
Missing prerequisites, namespace failures, and unsupported hosts fail closed with the provider's
`*_read_only_sandbox_unavailable` code. Parent-owned event logs remain outside
the child sandbox. Offline tests exercise linked worktree Git reads, denied
host writes, and process-group shutdown. Supervisor gates cover live providers.

Supervisor gates: before merge, run Claude claude-opus-5-5 with fixed inputs
through lens, routing, manager and all five PM schemas, validate output and
actual required read-only git use, and run Codex once with non-default effort.
Supervisor reports findings as PR comments; implement accepted Claude tips in a
fix commit. With launcher paused, Supervisor applies 019 after the final commit
(and down/up if an already-applied 019 changed). Engineers use only disposable
test DB migrations. After merge, Supervisor runs a finite throwaway issue with
pm and review.standard.manager set to Claude, verifies recorded values, resets
both settings, closes the throwaway PR unmerged, and cleans up. No mobile
changes or device verification apply.
