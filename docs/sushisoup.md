# sushisoup operator guide

## Runtime ownership

PostgreSQL `agent_runs`, `engineer_submissions`,
`review_workflow_selections`, `review_executions`, normalized review tables,
and `pm_step_executions` are the durable workflow truth. GitHub labels are a
human-visible projection, with `status:ready` also serving as the initial queue
signal for new Issues. `sushisoup run` can also queue an open issue directly.
Existing blocked or cancelled runs require `sushisoup resume`.

The production runtime consists of:

| Process | Command | Responsibility |
| --- | --- | --- |
| launcher | `sushisoup launcher` | claim ready issues and enqueue finite planning |
| PM steps | `sushisoup pm-step-service --config … --lock-file … --once` | bounded planning, review selection, handoff, PR preparation, and model-free triage |
| review | `sushisoup review-service serve --config … --lock-file …` | noninteractive review execution/publication; restarts itself onto a new binary when idle |
| PR watcher | `sushisoup pr-watcher --once` | persist PR, CI, conflict, and review facts |
| label projector | `sushisoup issue-label-projector --config … --once` | sole DB-to-GitHub issue-label mutation |
| escape observer | `sushisoup escape-observer --config … --once` | record post-merge reversal evidence without changing run status |
| workflow monitor | `sushisoup workflow-monitor --config … --once` | observe persisted stage durations and send deduplicated Slack alerts |

There is no watchdog or persistent PM service. Historical `legacy_pm` rows and
their metadata remain stored for audit, but active runtime refuses to start or
recover them. Operators must inspect such a row explicitly instead of replaying
an uncertain writer.

## Starting a run from the command line

```sh
sushisoup run 'owner/repo#123' --base release
sushisoup run https://github.com/owner/repo/issues/123 --config /path/to/repositories.yml
```

Like `sushisoup up`, `sushisoup run` uses an explicit `--config PATH` first.
Otherwise it looks in the sushisoup checkout you invoke it from, then under
`~/.config/sushisoup/`. If you started `sushisoup up` with a custom config
or started the launcher by hand with a different file, pass that same path
to `sushisoup run --config PATH`.

For a task in its own work repository, the issue must be open on github.com and the repository must be enabled.
Success prints the run ID and exits 0. The launcher picks up the queued row
when capacity is available, regardless of status labels. A refusal exits 2
and writes its reason to stderr. For an existing run, it shows the run ID
and status.

## Running a task from another repository

Add the work repository to `repositories.yml` and start the services with
`sushisoup up`. Use the same `--config` path for both commands when you
supply one. The GitHub CLI account needs read access to the source issue and
permission to push a feature branch and open a PR in the work repository.
Configure the CLI to use github.com.

1. Sync the fork and chosen branch yourself before starting. Use GitHub's
   **Sync fork** menu or `gh repo sync OWNER/FORK -b BRANCH`. Ensure the
   managed checkout and its push destination point to the fork.
   See [Sync a fork](https://docs.github.com/en/pull-requests/how-tos/work-with-forks/syncing-a-fork).
2. Enable Actions and the relevant workflows in the fork. Verify that at least
   one workflow runs on the work repository's PR and that required checks,
   branch filters, permissions, and any required secrets are configured for
   the chosen base. See [Enable a workflow](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/disable-and-enable-workflows#enabling-a-workflow).
3. Preview the task, read the entire title and body, then repeat the command
   with the displayed approval code.

   ```sh
   sushisoup run https://github.com/UPSTREAM/REPO/issues/123 --repo OWNER/FORK --base main
   sushisoup run https://github.com/UPSTREAM/REPO/issues/123 --repo OWNER/FORK --base main --approve CODE
   ```

The preview creates no run and escapes terminal controls. The approval binds
the source, exact task text, work repository and base. A mismatch displays the
current preview and requires its new code. Omit `--base` to use the work
repository's configured `default_branch`. The source labels, comments and
later edits have no role in the run. To supply your own body, add
`--task-file PATH` to both commands. The source body remains in the run
evidence, separate from the approved contract.

The Engineer has full access and runs with your logins. Approve the text only
after reading it and accepting that risk. The approval step adds no Engineer
isolation.

The branch, PR, reviews and CI belong to the work repository. Commits must
include the run ID. Use that ID for task attribution and leave both task issue
references and GitHub closing directives out of public text. Ask questions
on the work PR, or use the blocked workflow before a PR exists. You can open
an upstream PR manually when the work is ready.

Use `sushisoup run-evidence --run RUN_ID` to see the status, source, base,
block reason and recorded evidence. Slack reports external runs by run ID.
If GitHub confirms there are still no checks 15 minutes after the work PR
opened, the watcher blocks the run. Enable and trigger the fork's workflows,
then use `sushisoup resume --run RUN_ID`. If Issues are disabled in the work
repository, observations stay in the run record. A residual finding that
requires filing blocks until Issues are enabled and the run is resumed.

## Choosing a run base

Choose one `base:<branch>` label or pass `--base BRANCH` to `sushisoup run`.
Using both is refused even if the values match. With no selection, the run uses
`default_branch` from `repositories.yml`. The chosen branch on `origin` becomes the PR target. An open issue can have
one run per base branch. For example, run
`sushisoup run 'owner/repo#123' --base main` and
`sushisoup run 'owner/repo#123' --base develop` to start both independently.
The launcher reserves a branch and worktree name when it queues each run. It uses
`feat/123` and worktree `123` when available, and appends a short run ID when
another run already owns those names. Existing runs keep their names. Before
queuing another base, the launcher checks the existing runs' open PRs for
references that could close the issue. Replace closing references in PR text
with ordinary issue references. If an already-published commit can close the
issue, finish that PR before queuing another base. Follow-up pushes can add
safe commits to an existing PR with such a commit in its history. The launcher refuses
multiple `base:` labels, invalid branch names, the issue's own feature branch,
and explicitly selected branches confirmed missing on origin. Fix the labels
and leave `status:ready` in place. The launcher logs each refusal and uses the
ready-event marker in issue comments to avoid repeating the notice. Dry runs
only log refusals. A read or remote check that cannot be confirmed is retried
on a later cycle.

For an alternate base, the feature branch and worktree path must be free at
the initial start. A command-triggered run checks them at enqueue and again
when the launcher prepares it on its first claim. Once a run has been claimed,
resume can reuse existing work. The recorded base applies through resume, PR
creation, and conflict recovery. The launcher rechecks the ready label after
base validation and before a direct claim. It rereads the issue after either
kind of claim to verify eligibility and capture the planning contract.
`default_branch` still identifies the managed checkout. If a stale tracking
ref such as `origin/release` prevents fetching `release/next`, inspect the
stale ref and use `git remote prune origin` before resuming the run.

## Draft vertical slices

`sushisoup slice` drafts 1–5 implementation issues from exactly one of `--goal TEXT`,
`--goal-file PATH`, or `--from-issue N`. A source issue must be open. Pass
`--repo owner/name` to select a configured repository. The command reads
`--config PATH` when supplied, then checks the configured
`SUSHISOUP_SOURCE_CHECKOUT`, then `~/.config/sushisoup/repositories.yml` or
`repositories.yaml` when looking up an implicit configuration. It resolves
`main_checkout_path` or `workspace_root/default_branch` from that mapping.

- `--max-slices N` sets the plan limit. The default is 3 and the range is 1–5.
- `--dry-run` is the default. It prints Markdown in dependency order and makes
  zero GitHub writes. `--json` emits the validated plan instead, with zero-based
  dependency indices in the emitted order.
- `--create` publishes the issues in dependency order and inserts GitHub issue
  references into downstream contracts. With `--parent N`, it verifies that the
  parent is open before publication and links each draft as a sub-issue.
  A source labeled `observation` receives one comment listing the drafts and
  stays open. The creation summary includes the issue numbers, also available
  in order as `issue_numbers` with `--json`. If publication stops after creating
  some issues, the error names those issues. Inspect GitHub before retrying.
- `--engine E --model M --effort F` overrides the entire PM model setting.
  Otherwise the command reads the PM override from PostgreSQL when configured
  and falls back to the built-in PM defaults when there is no override.

Planning gives the model tracked paths and bounded excerpts from committed
source and tests in the configured checkout. It runs one structured invocation
in external temporary scratch. The OS sandbox
requires Linux `unshare` and `bwrap` or macOS `sandbox-exec`. Codex planning keeps
its login in isolated provider state and disables model-directed shell and
file tools, web search, and connected tools. Slice planning refuses Sakana
because its headless file reads cannot be scoped to these inputs. A Sakana PM
setting can be overridden for this command with a supported model triple.
The command validates each
contract and the full dependency graph before preview or publication.
Required verification must be obtainable in a worktree. Unordered slices
must have disjoint target paths.

The command writes no workflow database records and applies no labels.
After reviewing a published slice's contract, start it with
`sushisoup run 'owner/repo#123'` or manually add `status:ready` for a direct
launcher claim.

## Label projection

Lifecycle projection is exactly one of `status:ready`, `status:in-progress`,
`status:pr-open`, `status:ready-to-merge`, or `status:blocked`; done and
cancelled rows have none.
`attention:ci-failed`, `attention:conflict`, and `attention:review` are
independent booleans recorded from verified PR observations. Unmanaged labels
are preserved.

The projector loads the shared repositories config, selects only enabled
repositories owned by its authenticated runner/machine identity, takes a
PostgreSQL advisory lock per issue, re-reads all runs for the issue, and then edits GitHub. Among unfinished runs,
blocked takes precedence. Otherwise the least advanced run determines the
status label, and an attention label appears when any unfinished run needs it.
Malformed historical retry timestamps are treated as due rather than aborting
the batch. Failures only update projection retry metadata. Backoff is
exponential from 1 second and capped at 60 seconds; a later pass always derives
the target from the latest DB row, so intermediate transitions are skipped.

Run one pass manually:

```sh
mise -C app run issue-label-projector
```

## Review-to-PR flow

The Engineer commits a clean HEAD and invokes `sushisoup engineer-result` with the
pinned assignment step, orchestration generation, assignment base SHA,
submitted HEAD, result kind, and structured verification evidence. Candidate
acceptance atomically stores the typed submission and queues one deterministic
PM review-selection step. The PM can select only the persisted allowlist;
the backend remains `noninteractive` version `v1`. The bounded classifier and
finite selection freeze a standard or lightweight profile from permitted options;
uncertainty selects standard. Historical empty configurations retain their
original standard meaning. The immutable request and hash bind the selected
configuration. Applying that choice and creating the candidate-bound
`review_executions` row is one transaction.

`review_service` then publishes the canonical result in PostgreSQL;
`tmp/review-result.json` is only a rebuildable export. The PM-step service
atomically consumes the current execution and routes `fix_required` to the
existing bounded Engineer fix handoff, `clean` to PR preparation, and
feasible verification-only blocks back to the bounded Engineer repair path.
Product, permission, exhausted-budget and uncertain-writer blocks require human
attention; authoritative reviewer statuses and accepted deferrals remain intact.
A follow-up candidate
must name the current repair assignment whose prior review is already applied.

The pre-PR budget allows three repair rounds. The first repair patches the
current candidate. A follow-up finding that the review manager accepted in
repair-added lines can trigger one rewrite per claim generation. The runner
closes the bound Herdr workspace, appends a restore commit with the parent
base tree, and starts a fresh Engineer with the pinned policy. An interrupted
restore can resume from its reserved commit after confirming the old workspace
is closed or absent. An interruption after rotation requires inspection before
retrying terminal creation or delivery. The initial
Confirming Review can spend one remaining round on a patch. When a late
rewrite uses round three, a Confirming Review that needs changes blocks.

A Final Review after that patch can authorize a PR with residual code findings.
The runner files each finding as a GitHub issue labeled `release-blocker`,
omits `status:ready`, and includes the issue links in the PR body. A failed or
uncertain issue write blocks publication. On a service restart during filing,
the same preparation step reuses confirmed issue numbers. An unresolved issue
or PR writer reservation requires inspection before resuming. A Final Review
with outstanding verification blocks publication, including a review that
also reports code findings.

`sushisoup mark-pr-open` verifies the exact HEAD and the applied clean result
or revalidates the recorded residual PR against current GitHub state, including
its open status, repository, branches, reviewed SHA, and visible links to
every residual issue in the rendered PR body. PR preparation previews the exact
outgoing Markdown before creating a residual PR and checks the current GitHub
body before recording it as open. The preview is pinned to `github.com`. If
the preview fails, `sushisoup resume` retries the same preparation with its
confirmed issue numbers once the writer fence verifies no PR write was
reserved or started. `sushisoup run-evidence` lists repair
growth, rewrite history, and residual issue URLs under each generation's
`local_review_events`.
The command does not send a Slack notification. Ready-to-merge and blocked notifications
continue through their existing delivery paths.
No gate files, PM archives, reset CLI, terminal capture, composer inference, or
reviewer-to-PM delivery participates in this path.

## Resume a cancelled run

After investigating the cancellation, use the same command as blocked recovery:

```sh
sushisoup resume 'owner/repo#123' --reason 'Cancellation investigated; safe to retry'
```

The Issue must be open (reopen it first if closed). A cancelled run must have
no PR (`pr_number` must be empty); if it has a PR, create a new Issue instead.
Failed GitHub reads refuse resumption without changing the run.
The command changes `cancelled` to `ready` and records the authenticated actor,
database timestamp and reason in the existing `metadata.resume_history`. The
full audit, including previous status and cancellation reason, goes to append-only
`run_events`. It posts the
committed audit to the Issue. If posting fails, inspect the Issue and post the
saved audit manually; the DB transition has already committed.

For a cancelled run, the audit also preserves the previous Herdr identity,
workspace-close marker, delivery receipt and assignment. Resume clears those
active pointers and markers so planning can start Engineer in a new workspace.
It never reopens the old workspace or reuses its terminal ID. A stored workspace
requires a confirmed `closed`/`absent` cleanup marker before resume; otherwise
wait for cleanup or inspect the workspace before retrying.

The next launcher cycle reclaims the same finite run with a new generation.
It queues planning, which starts Engineer in a fresh terminal through the normal
assignment path. PR watching only delivers to an existing Engineer and never
creates or starts a replacement terminal.
`done` runs cannot resume. Relabeling an existing cancelled Issue
with `status:ready` never authorizes a claim, including pre-work setup failures.
For a new Issue, `sushisoup run` queues the first claim and `status:ready`
authorizes the launcher to claim it directly. Once an issue has a run, the
label never creates another one. Use `sushisoup run` to queue another base.

## Cancel a blocked run

```sh
sushisoup cancel --run <id> --reason 'Work is no longer needed'
sushisoup cancel --run <id> --reason 'Work is no longer needed' --config /path/to/repositories.yml
```

Cancel works for runs from external issues and runs with a task issue. It
requires the same owner database access and authenticated GitHub identity as
resume. Use `mark-blocked` first if the run is still active. An open PR recorded
on the run or found on its work branch prevents cancellation. Failed GitHub
reads leave the run unchanged. If PR preparation is applying or its writer is
uncertain, inspect and resolve the effect before cancelling.

The command records the actor, reason, and database timestamp in `run_events`
and prints one confirmation line with the verified Git worktree path. Pass
the same `--config` used by the supervising runner when it uses a custom file.
Otherwise cancel looks in the current sushisoup checkout, or the configured
`SUSHISOUP_SOURCE_CHECKOUT` when invoked elsewhere, then under
`~/.config/sushisoup`. It checks the local worktree and recorded branch in the
configured Git clone and matches the planning worktree when one is recorded.
The finished-run sweep closes the bound Herdr workspace.
The worktree and local branch stay on disk for manual removal.

GitHub access during cancellation is read-only. For task issues, the projector
leaves the issue and its labels alone while it has an explicitly cancelled run.

With no recorded PR, use `sushisoup resume --run <id>` after workspace cleanup.
A recorded closed PR stays attached to the cancelled run and prevents resume.
To continue that work, reopen the PR and resume while the run is still blocked.

## Blocked and done

A blocked transition commits its reason first. A best-effort issue comment tells
the operator to resolve the prerequisite and inspect uncertain external effects.
After confirming retry is safe, run
`sushisoup resume 'owner/repo#123' --reason 'Block investigated; safe to retry'`.
If the issue has multiple runs, the command lists them and requires
`sushisoup resume --run <id>`. Resume requires a blocked or cancelled run and
atomically appends the actor,
timestamp, reason and previous block/budget to `metadata.resume_history`. Use
`--reset-fix-rounds` only when granting a fresh `pr_review_fix_rounds` allowance;
other budgets stay unchanged. The committed audit is also posted to the Issue.
If that comment fails, the command reports the saved audit and returns nonzero;
inspect the Issue before posting it manually, since the DB transition has
committed. The launcher reclaims runs returned to `ready`. A resumed residual
preview returns to `reviewing` and continues the original preparation.
The label projector reflects DB status independently.

After a merged PR, the watcher commits `done` for that run. The projector
closes the issue when it has a merged run and every run is done or cancelled,
unless an explicit cancellation has paused projection for that issue.
A blocked sibling keeps the issue open. PR preparation uses non-closing issue
references. Preparation and Engineer follow-up pushes check incoming commits
for closing references to the shared issue. GitHub projection failures leave
the recorded run transitions intact.

## Engineer verification and blockers

Initial and fix handoffs instruct mobile engineers to discover/start an installed
Android emulator or Xcode/iOS Simulator and complete feasible normal-app tests
before stopping for missing physical devices. Record target, build/backend,
commands, results and evidence. Keep physical-only limitations visible; accepted
simulator scope applies, and explicit remaining device gates are not silently waived.

The handoff supplies an exact `sushisoup engineer-result` command. Run it with the
inherited runner DB identity and explicit coordinates. Use result kind
`candidate` for completed work, or `blocked`, `failure`, or `uncertainty` with
a specific summary when human attention is required. Its successful durable
acknowledgment is required; a comment or terminal text records no transition.
`app.engineer_blocked` remains only a compatibility adapter into this same
typed writer for already-delivered blocker commands.
The adapter waits up to 30 seconds for an applying handoff to be acknowledged.
If still pending, it exits unsuccessfully and can be retried after acknowledgment.
Malformed arguments (invalid evidence JSON, step/generation UUIDs, SHA format,
result kind, empty or non-object evidence, missing non-candidate summary, or
non-serializable evidence/details) are rejected with exit 2 without changing the
run state or notifying. Correct the arguments and resubmit if the assignment is
still current; these checks do not establish whether the run is active.
Stale, superseded, unowned, base-mismatched, changed-HEAD, or advanced
assignments are rejected. An identical replay returns the accepted row; reuse
with different payload or coordinates is rejected. The existing projector owns labels.
Do not substitute the legacy operator `sushisoup mark-blocked` command for this fenced
engineer protocol. No live runs or services are changed by editing the source;
promote the tested runner revision before expecting new handoffs to use it.

## Deployment

Install [the initial binary](#binary-and-self-update) and run `sushisoup init`.
The command generates `env`, `herdr.toml`, and `repositories.yml` under
`~/.config/sushisoup` with mode `0600` and adds `~/.local/bin/sushisoup` to use
from your PATH. It preserves existing settings and PATH entries. To refresh a
stale PATH link while keeping your settings, remove that link and rerun
`sushisoup init`. Use `sushisoup init --force` when you intend to replace all three
settings files with starter templates and replace an existing PATH entry.
The runner must own `~/.config`, and group and other users must have no write
access to it. On macOS, remove ACL grants that let other accounts write to
the default configuration path or read the default `env` file. ACL grants
limited to the runner are allowed.

Start PostgreSQL 17. Replace the placeholder DB URL in `~/.config/sushisoup/env`.
Keep the generated `SUSHISOUP_RUNNER_ID` and `SUSHISOUP_MACHINE_ID` stable.
Use one `KEY=value` assignment per line, with quotes as needed. Double quotes
support `$HOME`. Each CLI reads the file directly. Keep the optional Slack
webhook in the private env.

Install and authenticate `gh` and the coding CLIs you use
(`codex`, `claude`, `opencode`), and install Herdr.
Run `herdr integration install <engine>` for those coding CLIs and verify with
`herdr integration status`. For `agy`, use the Engineer setup below. Ensure
your runtime PATH finds the coding CLIs.
Claude, opencode, and agy PM or review calls require `/usr/bin/sandbox-exec` on
macOS or system `unshare` and bubblewrap in `/usr/bin` or `/bin` on Linux.
Sakana PM and review calls require the Linux sandbox.
On Linux, allow both tools to create user namespaces under the runner account
and initialize opencode's `~/.local/share/opencode`, `~/.local/state/opencode`,
and `~/.cache/opencode` directories before selecting opencode for headless calls.
Linux checks the configured mounts before recording a PID. Its private `/tmp`
contains invocation scratch and Claude's temporary runtime files. The Linux
runner sets the provider's `TMPDIR` to the private scratch directory. On macOS,
Claude uses
`/private/tmp/claude-<uid>` and exact `/private/tmp/claude-<lowercase-hex>-cwd`
tracking files. See the [review sandbox contract](noninteractive-reviews.md#headless-filesystem-sandbox).
Edit `~/.config/sushisoup/repositories.yml` and prepare a base checkout for each
enabled repo, at `<workspace_root>/<default_branch>` or `main_checkout_path`.
Trust each Codex worktrees root as described below. Prepare the runner with these commands.

```sh
sushisoup db migrate
sushisoup doctor
sushisoup provision-labels
```

Run `sushisoup herdr-server` in its own terminal or service. Use
`SUSHISOUP_HERDR_SERVER_MODE=external`, the default in the generated env.
To enable automatic updates from outside the sushisoup checkout, set
`SUSHISOUP_SOURCE_CHECKOUT` to its absolute path in the private env.
Then run `sushisoup up` from any directory. On SIGINT or SIGTERM it stops scheduling
passes, drains active work and releases its locks. It holds `up.lock` under
`~/.local/state/sushisoup`. PM and review keep their own service file and PostgreSQL
session locks. PostgreSQL bounds each supervised statement to five seconds, and
the client bounds stalled socket I/O to seven seconds. Shutdown lets the review
service record its in-flight result on the session that owns its advisory lock.
A canceled state transition gets one retry on that session. If the database
outcome remains unconfirmed, `sushisoup up` exits with status 3 and review recovery
inspects the durable execution state on its next start. The lock files can
remain on disk after shutdown. Use
`sushisoup up --config PATH` to choose the shared repositories config and
`--lock-file PATH` if you need a different supervisor lock path. The launcher,
PM, PR watcher, label projector, workflow monitor, and escape observer run
every 15s, 5s, 20s, 10s, 5m, and 5m respectively after each prior pass.
The review service runs continuously. A review failure stops the supervisor.

Review reads allow up to 16 MiB per structured artifact and limit the JSON
structure of saved decisions and metrics. The review worker checks external
full diffs in chunks against the manifest's byte count and SHA-256. A
publication already in progress has a two-second grace period to finish the
diff check after acquiring the publishing row lock and observing shutdown.
Its terminal state is recorded on the advisory-lock session. Model logs are
created exclusively inside the worktree's per-attempt log directory.

### Switch from launchd to sushisoup up

For the project rename, follow [Production cutover](#production-cutover).
At a safe idle point, retire the seven sushisoup worker jobs before running
`up`. An interval worker can run concurrently with the supervisor if its
LaunchAgent is still loaded. If replacing a legacy Herdr job with
`sushisoup herdr-server`, first inspect active Engineers in that session. They
do not resume automatically on server restart.

```sh
for worker in launcher pm-step-service review-service pr-watcher issue-label-projector workflow-monitor escape-observer; do
  launchctl bootout "gui/$(id -u)/local.sushisoup.$worker"
done
# Only when switching the Herdr server as well:
launchctl bootout "gui/$(id -u)/local.sushisoup.herdr-server"
```

Confirm the jobs are unloaded with `launchctl print`. Move retired plists out
of `~/Library/LaunchAgents` so they do not reload at login. If retaining the
dedicated Herdr LaunchAgent, keep `SUSHISOUP_HERDR_SERVER_MODE=launchd` (or unset).
Move the old launcher’s `WorkingDirectory` value to
`SUSHISOUP_SOURCE_CHECKOUT` in the private env if you want to retain automatic
updates. You can run the [deployment check](#supervisor-deployment-check) before resuming dispatch.

### Optional launchd deployment

The templates in `examples/launchd/` use the same private env, repositories
config and state directory. Set their log paths if using them. For automatic
updates, set `SUSHISOUP_SOURCE_CHECKOUT` to the absolute sushisoup checkout path
in the private env so the launcher can find it. Start the jobs with
`launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/<job>.plist`.
The `/bin/zsh -lc` wrapper keeps launchd's executable constraint on the system
shell when updates replace the binary by rename. A changed plist must be
booted out and bootstrapped again at a safe idle point to update its registered
program. Verify with `launchctl print` that `program = /bin/zsh` and the next
scheduled run succeeds. A completed interval run has no PID.
`last exit code = 78: EX_CONFIG` with no log progress can indicate launchd refused
startup before sushisoup executed. The LWCR/BTM trigger reported in #294 remains
unconfirmed.

### Supervisor deployment check

During a maintenance window with the launchd workers stopped, or in an isolated
environment, run `sushisoup doctor`, `sushisoup model-settings show`, and `sushisoup up` from
`/tmp` using the installed binary via PATH and the two generated config paths.
Verify one cycle of each pass and a graceful exit on SIGTERM. Use the
[Detection canary](#detection-canary) for Herdr gateway or startup changes.

### Binary and self-update

`sushisoup` is built from `cmd/sushisoup` and installed by rename at
`~/.local/share/sushisoup/bin/sushisoup`. `sushisoup version` reports the embedded
checkout commit. Before every cutover, run `sushisoup doctor`. It validates the
database URL and runner identity, then checks for `gh` and `herdr` on the
runner's `PATH`. It also checks for executable `/usr/bin/sandbox-exec` on macOS.
On Linux, it requires `unshare` and `bwrap` to be regular files with execute bits
in `/usr/bin` or `/bin`, using the review runner's lookup. It connects to
PostgreSQL and verifies that `schema_migrations` is clean and matches the
embedded highest migration. A failed check exits with status 1 and reports
what to check without printing environment values or raw database errors.

Self-update runs inside `sushisoup launcher`. It builds the target commit from a
temporary git archive before fast-forwarding the checkout, then renames the
binary. A failed Go build gates the fast-forward, retries every cycle, and posts
Slack once per failed SHA. A missing or stale installed binary is repaired
without changing git HEAD, and a rename failure is repaired on the next cycle.
A prompt rendered in the short gap before the rename may need to be rerun. If
the launcher fails before self-update, nothing deploys.

Set `SUSHISOUP_SOURCE_CHECKOUT` to the absolute sushisoup checkout path to enable
self-update when running outside the checkout. The supervisor pins one
repositories config path at startup for its seven repository workers. Its
`claude-sign-in` worker checks the runner's Claude sign-in every minute and
attempts renewal when the access token has five minutes or less remaining.
Pass `--config` to
override discovery in the current sushisoup checkout and then under
`~/.config/sushisoup`. When review detects a replaced binary while idle, `up`
drains and restarts the whole supervisor with the original arguments and
process environment, so the new binary can read the current env file. With
individual launchd jobs, subsequent invocations pick up the replacement and
launchd restarts the idle review service.

For an initial install, run the following from the source checkout. For manual
recovery, first fast-forward the main checkout to the intended commit with
`git -C ~/sushisoup/main merge --ff-only origin/main`.

```sh
mkdir -p "$HOME/.local/share/sushisoup/bin"
GOTOOLCHAIN=local go build -trimpath -ldflags "-X github.com/uuta/sushisoup/internal/version.Commit=$(git rev-parse HEAD)" -o "$HOME/.local/share/sushisoup/bin/.sushisoup-recovery" ./cmd/sushisoup
mv "$HOME/.local/share/sushisoup/bin/.sushisoup-recovery" "$HOME/.local/share/sushisoup/bin/sushisoup"
```

### Production cutover

The Supervisor performs this maintenance after the rename commit merges.
The old self-updater builds `./cmd/uuter` from the remote archive before it
fast-forwards local `main`. That build fails once the command moves. The old
runner keeps running and skips `git merge --ff-only`, so cutover requires a
manual stop and checkout update.

1. **Stop claims and confirm quiescence.** Pause every launcher that can write
   to the database. For launchd, unload `local.u-agents.launcher` first. For
   a foreground `uuter up`, send SIGTERM and wait for it to drain and exit.
   Stop any separate launcher and disable automated restarts. If runs still
   need to finish, run their old standalone workers with the existing
   configuration while keeping the launcher stopped. Use the
   [DB quiescence query](../app/db/README.md#production-cutover) to verify
   that no run is in progress before proceeding.

   Before a GitHub rename, leave the old repository coordinate and its
   escape-observer configuration in place until every observation window for
   that repository has closed. Keep the old escape-observer job running or
   run `uuter escape-observer --config "$HOME/.config/u-agents/repositories.yml" --once`
   with the actual old configuration path until
   the [open-window query](../app/db/README.md#drain-escape-observation-windows)
   returns zero rows. A completed run can still have an open window. At
   expiry, the observer must successfully complete its final pass under the
   old coordinate to catch linked Revert PRs whose bodies name that
   repository. Postpone the rename if any window is still open or its final
   pass fails.

   Unload the remaining old LaunchAgents, including the Herdr server, then
   delete their plists. For a job already unloaded, confirm its absence with
   `launchctl print`. Stop on any other unload failure and resolve it before
   deleting the corresponding plist.

   ```sh
   for job in launcher pm-step-service review-service pr-watcher issue-label-projector workflow-monitor escape-observer herdr-server; do
     launchctl bootout "gui/$(id -u)/local.u-agents.$job"
   done
   ```

   After confirming all old jobs are unloaded, remove their plists:

   ```sh
   for job in launcher pm-step-service review-service pr-watcher issue-label-projector workflow-monitor escape-observer herdr-server; do
     rm -f "$HOME/Library/LaunchAgents/local.u-agents.$job.plist"
   done
   ```

   Confirm that no `local.u-agents.*` job is registered or has a plist left in
   `~/Library/LaunchAgents`. Check the process list and terminals for any
   remaining `uuter up`, standalone workers, old Herdr server or worker child
   process. Stop any remaining process and repeat the DB quiescence check.

2. **Update the checkout and install the new binary.** If renaming the
   repository or moving `~/uuter` to `~/sushisoup`, do that while workers
   are down. Use the actual main checkout path in the first line below.
   After a GitHub rename, set `origin` to the new URL on the main checkout.
   After moving directories, run `git worktree repair` from the main checkout
   with the new paths of any surviving linked worktrees, and confirm their
   paths and branches with `git worktree list --porcelain`. Update any
   agentsview repository and workspace paths to match.

   For example, after a GitHub rename, run
   `git remote set-url origin https://github.com/uuta/sushisoup.git` from
   the main checkout. Then update and verify the checkout:

   ```sh
   cd "$HOME/sushisoup/main"
   git fetch origin
   git merge --ff-only origin/main
   git rev-parse HEAD
   git rev-parse origin/main
   ```

   Confirm both SHAs match and contain the merged rename. From that checkout,
   [build and install the binary](#binary-and-self-update) with
   `-X github.com/uuta/sushisoup/internal/version.Commit=<sha>`. Then run:

   ```sh
   "$HOME/.local/share/sushisoup/bin/sushisoup" init
   "$HOME/.local/bin/sushisoup" version
   ```

   Confirm the reported SHA and the PATH link target. Update shell startup and
   service settings to remove old path and env overrides, including any
   sourcing of `~/.u_agents_env.zsh`.

3. **Transfer runtime configuration.** In the generated owner-only
   `~/.config/sushisoup/env`, carry forward the actual connection URL, the
   same stable runner and machine IDs, and the optional Slack webhook under
   `SUSHISOUP_DATABASE_URL`, `SUSHISOUP_RUNNER_ID`, `SUSHISOUP_MACHINE_ID`,
   and `SUSHISOUP_SLACK_WEBHOOK_URL`. Set `SUSHISOUP_SOURCE_CHECKOUT` to the
   absolute main checkout path after any move. Set
   `HERDR_CONFIG_PATH="$HOME/.config/sushisoup/herdr.toml"` and
   `SUSHISOUP_HERDR_SESSION="sushisoup"`. Use
   `SUSHISOUP_HERDR_SERVER_MODE=external` for a separate terminal or dedicated
   service and `SUSHISOUP_HERDR_SERVER_MODE=launchd` for the Herdr LaunchAgent.
   Carry forward custom Herdr settings and repository settings. Update
   `full_name`, `workspace_root` and any explicit `main_checkout_path` in
   `~/.config/sushisoup/repositories.yml`.

   If `workflow_monitor.slack_webhook_env` explicitly selects
   `U_AGENTS_SLACK_WEBHOOK_URL`, change it to `SUSHISOUP_SLACK_WEBHOOK_URL`
   or remove the selector to use that default. Keep custom selectors paired
   with the corresponding webhook variable in the new env.

   Verify the new env and retire the old secret-bearing files before restarting.
   Remove `~/.config/u-agents/env`, any previous env override file, and
   `~/.u_agents_env.zsh` if it contains credentials. If you need a rollback
   copy, store it outside the filesystem exposed to the runner's providers.
   The Linux sandbox masks both default env paths during the transition.

   If retaining the existing `u-agents-postgres` container with the
   `u_agents` database and `uuter_u_agents_pgdata` volume, keep the container
   and point `SUSHISOUP_DATABASE_URL` at it. Do not run the new
   `app/compose.yml` or `mise -C app run db-up` for this cutover. They target
   a fresh sushisoup database and volume.

4. **Update DB coordinates after a GitHub rename.** With workers still stopped,
   run the [repository coordinate transaction](../app/db/README.md#repository-coordinate-transaction).
   This keeps exact repository matching for launcher, escape-observer and
   run-evidence. If the GitHub name stays the same, skip this transaction.

5. **Verify and restart.** Run `sushisoup db status` and `sushisoup doctor`
   and verify a clean schema at version 36. If workflow monitoring is enabled, run
   `sushisoup workflow-monitor --config "$HOME/.config/sushisoup/repositories.yml" --once`
   to verify that the selector resolves and the monitor pass succeeds. Then
   start the new Herdr server and `sushisoup up`, or install the new LaunchAgents
   with their local absolute log paths. Check the logs for a successful worker cycle.

### Model settings

Migration 019 adds `model_catalog` and `model_role_settings`. Owner commands:

```sh
sushisoup model-settings show [--json]
sushisoup model-settings set <role> <engine> <model> <effort>
sushisoup model-settings reset <role>
sushisoup model-settings catalog-add <engine> <model> <effort>...
sushisoup model-settings catalog-remove <engine> <model> [<effort>...]
```

After applying migration 033, the owner can select opencode for future
Engineer terminals. Migration 034 also allows opencode for PM and review.

```sh
opencode auth login
herdr integration install opencode
sushisoup model-settings set engineer opencode anthropic/claude-haiku-5-5 high
```

`set` checks the model and effort against opencode’s model list and adds the
selection to the catalog automatically. Use `opencode models` to see available
model names. Use the variants available to your opencode account. No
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

#### Antigravity CLI for Engineer

Apply migration 035, start `agy`, and complete its login flow. The following
commands install the Herdr integration and select a model for future Engineer
terminals.

```sh
herdr integration install antigravity-cli
sushisoup model-settings set engineer agy gemini-4-carbon high
# Or choose a fixed-effort model
sushisoup model-settings set engineer agy gemini-pro-orchestrator default
```

The picker and `set` use `agy models`. A slug like `gemini-4-carbon-high`
becomes model `gemini-4-carbon` and effort `high`. Fixed-effort models use
`default` and start without `--effort`. The runner passes inline settings to
Herdr's `--kind agy`, with no changes to the CLI's user settings file.
The inline `trustedWorkspaces` list contains only the exact Engineer worktree.
Authentication stays with `agy`.

Migration 036 allows the same models for PM, each standard lens and its manager,
and the lightweight combined reviewer and manager. Set the role after login.

```sh
sushisoup model-settings set pm agy gemini-4-carbon high
sushisoup model-settings set review.standard.requirements agy gemini-4-carbon high
```

Headless calls use stream-json and disable the CLI's terminal sandbox because
the runner supplies OS confinement. macOS permits writes only to invocation
scratch, `/dev/null`, `/dev/ptmx`, and numbered `/dev/ttys*` devices. Linux gives
`agy` a private `/dev` for PTY access and private `/tmp` for scratch, with the host
mounted read-only. The CLI log goes to `agy.log` inside scratch on both platforms.

With the runner paused, Supervisor applies migration 036 using the PR-head
binary and verifies it with `sushisoup doctor`. Run a throwaway issue with PM
and one standard lens set to `agy`. Confirm both complete, check for
`engine='agy'` in `model_call_usage`, and verify that the reviewer cannot write
to the worktree or `~/.gemini`. Reset both role settings after the check.

### Sakana Code for PM and reviews

Migration 037 enables `sakana` for Linux PM and every review role, including
the standard lenses and manager and the lightweight combined reviewer and
manager. Engineer cannot select Sakana because Herdr does not expose that
agent kind. macOS returns `sakana_read_only_sandbox_unavailable` before
starting the provider.

Log in with `sakana` and run it once to populate `$HOME/.sakana/models.json`.
The picker and `set` use enabled cached models with `high` and `xhigh`.
Both discovery and execution use `$HOME/.sakana`. Custom `SAKANA_HOME` is
unsupported. The owner command and the runner resolve a relative `HOME`
from the runner user's OS account home. Use the resolved absolute `HOME` to
log in and initialize the CLI cache. Headless execution requires the home to
be outside the issue worktree.

```sh
sushisoup model-settings set pm sakana fugu-max high
sushisoup model-settings set review.standard.requirements sakana fugu-max xhigh
```

Before changing the live database, Supervisor runs the PR-head binary with
real Sakana inside the Linux sandbox against a throwaway repository and
database. Run from a path allowed to create user namespaces. Confirm that
authentication succeeds, the result passes schema validation, and Sakana
cannot write to the worktree or `$HOME/.sakana`. Verify that the CLI shell
cannot open `$HOME/.sakana/credentials.json`. Resolve any credential access
before merging.

With the runner idle, apply migration 037 using the PR-head binary and verify
current main still works against it. The older `doctor` reports a schema
version mismatch until the new binary is installed. Save the overrides for
`pm` and `review.standard.requirements`, including unset roles, and set both
to Sakana for a throwaway issue using `standard/v1`. Confirm PM and the
requirements lens complete and `model_call_usage` has completed Sakana rows
for both `pm` and `review`. Restore both overrides after the check, using
`reset` for roles that were unset. If the check fails, leave schema version
37 in place and preserve the recorded usage.

### Finite planning competition

The built-in `pm.challenger` defaults to `claude/claude-opus-5-5/medium`,
already seeded in `model_catalog`. Finite planning runs a competition when the
effective challenger differs from `pm` in engine or model. The role picker
offers the same PM engines, including Sakana on Linux.

For single-call planning with the default primary, run:

```sh
sushisoup model-settings set pm.challenger codex gpt-6.1-sol low
```

For a customized primary, match its engine and model. Effort can differ.
`sushisoup model-settings reset pm.challenger` restores the built-in Claude
challenger. Settings changes apply to new claims. Already queued and pre-start
retry steps keep their planning policy.
See the [migration 038 runtime note](../app/db/README.md#finite-planning-challenger-migration-038)
for how the launcher snapshots the effective challenger.

Before merge, the Supervisor pauses production claims, builds the PR head,
and runs `sushisoup db migrate && sushisoup doctor`. Expect
`schema version=38 dirty=false expected=38`. Immediately after deployment, the
Supervisor sets a distinct challenger and runs one small canary issue. Check
`model_call_usage` for `planning_primary`, `planning_challenger`, and
`planning_synthesis` with `source = 'pm'`. Check that
`sushisoup run-evidence --repo owner/name --issue 123` shows one
`planning_competition` event in the canary generation and that the Engineer
handoff includes a behavioral Proof Matrix.

## Workflow monitor

Migration `014_workflow_monitor` creates append-only `run_status_history`, its
local `agent_runs` trigger, and the separate `monitor_notifications` delivery
ledger. Apply it before enabling the job. Existing unresolved runs receive one
`baseline` observation at migration time; their earlier transitions are not
inferred. Alerts for those rows say the measured duration is partial and “at
least since” that baseline timestamp.

Configure the top-level `workflow_monitor` mapping shown in
`app/config/repositories.example.yml`. Each threshold has a supported `rule`, a
stable `level`, and positive `seconds`; stage-dwell rules may also restrict
`statuses`. `slack_webhook_env` names the environment variable holding the
Slack incoming-webhook destination. Keep that secret in the private runtime
env file. Run one bounded pass with:

```sh
mise -C app run workflow-monitor
```

The monitor runs every five minutes under `sushisoup up` and logs a summary of
runs, violations, and delivery outcomes. The optional launchd job sends these
logs to `~/Library/Logs/sushisoup-workflow-monitor.log`. A confirmed failed Slack attempt
remains pending and is retried by a later pass; successful delivery is recorded
only after Slack returns successfully. A timeout, lost response, process
interruption, or commit failure after sending remains `uncertain`/`sending` and
is never automatically redelivered because an incoming webhook has no safe
idempotency key. Operators may inspect those rows without changing workflow
state. Set `workflow_monitor.enabled: false` or unload the monitor plist to
disable it safely. Neither action changes workflow execution.

All durations are **sushisoup-observed persistence times**, measured from committed
PostgreSQL transition timestamps. They are not exact GitHub mergeability times.

On macOS, each enabled monitor pass also checks registered runner jobs for
`last exit code = 78` while they are not running. It writes a warning and sends
a Slack alert before opening the database, so a database outage does not hide
this startup failure. Absent opt-in jobs are skipped. These operational alerts
repeat on each five-minute pass until recovery; they do not use the per-run
notification ledger. Log-gap/resume detection remains part of #292.

## Dedicated Engineer terminal and deployment gates

PM steps that failed before process startup may retry once: planning, triage,
fix_handoff and pr_preparation with `queue_deadline_exceeded`,
`service_shutdown_before_start` or `deadline_exceeded_before_start`, only with
no recorded process PID. The transaction locks the step and run, verifies the
current generation and runner/machine and refuses finished runs. It queues the
same input, hash, source, parent and recorded nullable engine/model/effort under
`<original key>:retry`, with a fresh 900-second deadline, and retires the failed
original as `effect_state=applied` without clearing its error. It leaves the run
unchanged. Only one failure is handled per service pass. A retry
that expires or fails blocks with an earlier-retry explanation; review_selection
and all other failure codes retain their blocking behavior. Uncertain writers
and recorded processes never qualify for automatic replay.

`sushisoup mark-blocked` refuses ready, done and cancelled runs; it cannot reopen a
finished run. Active and already blocked runs keep the existing behavior.

Only the finite Engineer is interactive. Planning, review selection, fix handoff,
review and PR preparation remain bounded processes. Triage deterministically
projects the applied review next_step without calling a model; its durable step
row and transactional child-step application remain in place. The Engineer submits a typed
candidate; `pr_preparation` owns publication and the single PR. No terminal state
is a workflow completion signal. The five existing PR watcher prompt texts are
unchanged, including their deferred push-wording conflict.

`sushisoup init` generates `~/.config/sushisoup/herdr.toml`. `sushisoup herdr-server`
loads the configured `HERDR_CONFIG_PATH` (defaulting to that file) and starts
the dedicated session without passing database or Slack credentials to Herdr.
`SUSHISOUP_HERDR_SESSION` defaults to `sushisoup`; choose a dedicated name other than
`default`. The config uses an executable login shell and sets
`[session] resume_agents_on_restore = false`. A server restart leaves the
original Engineer missing. Do not relaunch, adopt or prompt a restored occupant.

`SUSHISOUP_HERDR_SERVER_MODE=external` works on macOS and Linux. Before
`Open`, `PrepareEnvironment`, `Start`, and `Deliver`, it requires
`herdr --session <name> status server --json` to confirm the dedicated server is
running. A stopped server or invalid status aborts the operation. Use external
mode for a separately started `sushisoup herdr-server`.

In the default or `launchd` mode on macOS, the gateway
checks `local.sushisoup.herdr-server` with launchctl. If the job has no PID while
`herdr --session "$SUSHISOUP_HERDR_SESSION" status server --json` reports a running
server, it stops the operation before any further Herdr calls. The existing
`ReplacedAgent` blocked path records code `unmanaged_server` and this reason:

> sushisoup の Herdr サーバーが launchd のジョブで動いていない。`herdr --session "$SUSHISOUP_HERDR_SESSION" server stop` で止めると launchd が正しいサーバーを起動する

Investigate the current Engineers before stopping that server: Engineers running
there will not return (`resume_agents_on_restore = false`). Resuming a blocked
run retains its saved Engineer identity and does not create a replacement. For
a run without a PR, use the existing cancellation, confirmed workspace cleanup,
and [resume from cancelled](#resume-a-cancelled-run) procedure. For a run with a PR,
inspect the PR and artifacts and finish manually or hand off to a new Issue.
sushisoup never stops or replaces the server automatically. Do not point
`herdr machine add` at sushisoup's session.

A job with a PID passes this gate; when both job and server are stopped, existing
startup/delivery handling applies. Non-macOS hosts in this mode skip the
launchd check. Unknown mode values fail on every OS. Raw
launchctl output is never included in the reason because it may contain secrets.

The gateway opens the existing absolute worktree path and persists the returned
opaque workspace, root pane and terminal IDs and a unique valid agent name with
the session. The Engineer shell checks its identity by invoking sushisoup, which
resolves the private env file. Its runner/machine IDs must match the service. No credential values go in
Herdr `--env` or any other argv. Trust the repository worktrees root in
`~/.codex/config.toml` as an operator prerequisite. A `trust_directory` blocker
sends nothing and names this prerequisite; automatic dialog answers are forbidden.
Codex uses fixed permission flags and `check_for_update_on_startup=false`, with
default title behavior. Startup can wait 120 seconds; startup timeout never sends
an assignment and retries reuse the stored original identity.

Before each initial/follow-up prompt, the gateway verifies original identity and
requires idle/done plus a matched manifest rule from `agent explain --json`.
For `agy`, the gateway also accepts `default_known_agent_idle_fallback` when
both states are idle/done, the manifest version is present, neither detection
nor state update was skipped, and every evaluated rule is unmatched. The
`bottom_non_empty_lines(2)` preview must show the horizontal rule and
`? for shortcuts` footer. A bare fallback and working, blocked, or unknown
states reject delivery. Submit
waits **only** for working/blocked, with `--timeout 15000`. Working acknowledges
delivery. Blocked after submit acknowledges delivery with an inspection blocker.
`agent_blocked` sends nothing; stalled or timed-out submit is uncertain and
**must never automatically resend**. Existing finite-effect/PR receipt fences
survive crashes. Receipts retain the precheck snapshot (manifest version/rule or
fallback reason) and submit outcome; no observation table is introduced.

A new dispatch may roll back only an explicitly acknowledged, newly created,
unchanged, unoccupied workspace when a DB re-read proves identity was not saved.
Ambiguous creations are reconciled by exact live checkout path and returned IDs;
no ownership is inferred from labels, ordering, or a snapshot difference alone.
Keep the Engineer after PR creation for follow-ups. After merge reconciliation
and PR checking, each watcher pass sweeps this runner/machine's finite `done`
and `cancelled` runs with a stored workspace and no `herdr_workspace_close`
marker. One API snapshot per session verifies the workspace ID, exact checkout
path, stored pane/terminal and either no agents (including after restore) or
exactly the recorded agent name, pane, terminal and engine. A full match closes
the workspace even mid-turn; finished runs already refuse Engineer results.
`workspace close` never deletes Git worktrees or branches. Hand-opened workspaces
without a stored run are untouched.

A successful sweep records `{state: closed|absent|mismatch, at, workspace_id,
reason}` under `metadata.herdr_workspace_close`, guarded by terminal status and
the same workspace ID. All marker states are final; mismatch leaves the
workspace open and logs once. Failed snapshots skip the entire sweep without
markers; close failures retry on a later pass. Cleanup failure never fails or
delays the preceding merge/PR work. Existing finished rows are swept too.

Merge reconciliation also observes blocked issues in aliased GraphQL batches
of 100 per repository. A closed issue cancels a blocked run only after a
successful `no_matching_pr` observation or `not_merged` with a closed PR.
Merged runs complete as `done` first. Errors, ambiguous or unverified evidence,
coordinate mismatches, reopened issues and open PRs leave the run blocked.
Failed issue-state reads cancel nothing for that repository. Cancellation
compares the generation, runner/machine, branch, PR and blocked status in one
UPDATE, clears the block and lease, and records
`metadata.cancel_reason = "issue closed while blocked"`. The finished workspace
sweep then closes it. Blocked runs with open issues retain the Engineer for
manual work and explicit `ready` resumption.

`tmux_window` remains NOT NULL as the `{repo}-{issue}` display label. It and
`pm_pane` never identify Herdr resources. Only newly inserted runs receive the
`engineer_terminal_backend=herdr` pin that allows first-time provisioning;
reclaim never adds it to an existing row, and a legacy row with incomplete
identity yields a terminal-only blocker instead of being adopted. Labels,
notifications and merge completion keep working for legacy rows and when the
Herdr server is absent.

### Detection canary

Rerun this before re-enabling dispatch whenever the Codex CLI version changes,
and before merging any change to the Herdr gateway. Pause dispatch, then use the
gateway and fixed Engineer command in a throwaway named session started by the
candidate `sushisoup herdr-server`, with pane width at most 42 columns. Check the
gateway with `SUSHISOUP_HERDR_SERVER_MODE=external` and a turn lasting at least
15 seconds. Sample state at
intervals no greater than 0.5 seconds to prove working holds throughout; a
separate `agent wait` must return no earlier than turn end. Verify manifest
version and matched rule ID in the delivery receipt. A failing canary blocks
dispatch.

For migration 035, the Supervisor pauses the runner, applies the migration
with the PR head binary, and installs the `antigravity-cli` integration. Run
this canary with `agy` and verify its working rule, and its matched idle rule
or the idle footer evidence before prompt delivery. Then use a
throwaway issue to confirm an `agy` Engineer can implement a change and
submit a durably acknowledged `engineer-result`. Reset the Engineer setting
to its default afterward.

Direct `gh` calls for CI failure classification time out after 30 s; pm-step-service records health beside its lock file and sends Slack alerts after three consecutive failures and on recovery.

## Escape observer setup

The escape observer runs every five minutes under `sushisoup up`. For a standalone
pass, run `sushisoup escape-observer --config "$HOME/.config/sushisoup/repositories.yml" --once`.
It uses the runner's DB identity and requires migration 024. The optional
launchd plist also runs every 300 seconds. Warnings identify records whose reads
failed, including final passes that must retry. The observer needs no Slack
destination and selects enabled repositories from the shared config.
