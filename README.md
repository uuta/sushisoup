<p align="center">
  <img src="docs/assets/logo.png" alt="A salmon nigiri soaking in a bowl of miso soup" width="200">
</p>

# sushisoup

sushisoup turns a GitHub issue into a reviewed pull request, on your own machine.

## Why sushisoup

- **Local Issue-to-PR control plane.** Your local `codex`, `claude`, `opencode`, or `agy` CLI writes the code, and Herdr shows the terminal. sushisoup controls the workflow and deterministically enforces state transitions and review gates. Prompt packs provide instructions, and terminal multiplexers manage terminals.
- **OS-isolated review.** The Engineer can write to the worktree. Independent Reviewers inspect the committed diff with read-only access. sushisoup binds the review input by SHA-256 and uses OS sandboxing such as `sandbox-exec` on macOS and `bwrap` on Linux.
- **Transactional state and strict review scope.** PostgreSQL is the source of truth for run generations and side effects. The runner fences stale writes, deduplicates effects, and never automatically retries a write whose outcome is uncertain. Only issue-contract violations and bugs that can occur in practice count as Must-fix findings. This keeps the repair loop focused and limits unnecessary code churn.

License: [Apache-2.0](LICENSE)

To see what a run records without installing anything, read [one real run, from issue to merged PR](docs/run-evidence.md). It shows the issue contract, the reviewed diff, the Reviewers' findings, which findings were rejected, and the cost.

Write an issue and run `sushisoup run 'owner/repo#123'` or add `status:ready`. sushisoup plans the work, starts a coding agent (the Engineer) in its own git worktree, reviews the result with separate agents, and opens a PR. It then checks CI, merge conflicts, and review comments until the PR is ready to merge. You review and merge it yourself.

sushisoup runs `codex`, `claude`, `opencode`, and `agy` for Engineer, PM, and review roles. Each CLI handles its own login; sushisoup stores no model API keys.
On Linux, `sakana` (Sakana Code) is also available for PM and all review roles.

Finite planning uses `pm.challenger`, which defaults to
`claude/claude-opus-5-5/medium`, already seeded in `model_catalog`. For
single-call planning, set the challenger to match the active `pm` engine and
model. With the default primary, run
`sushisoup model-settings set pm.challenger codex gpt-6.1-sol low`.

## How a run goes

<p align="center">
  <img src="docs/assets/flow.png" alt="An issue moves along a conveyor-belt lane: you add status:ready, the Launcher claims it, the PM prepares the assignment, the Engineer implements and commits, Reviewers check the commit read-only in a sandbox, the PM opens the PR, and the PR watcher checks CI, conflicts, and comments until the PR is status:ready-to-merge and you merge it. Required fixes from the Reviewers or the PR watcher go back to the Engineer. If the run cannot continue safely it becomes status:blocked until you run sushisoup resume." width="880">
</p>

1. **You** run `sushisoup run` for an issue or label it `status:ready`.
2. **Launcher** claims it and creates a worktree on branch `feat/<issue number>`. The issue label becomes `status:in-progress`.
3. **PM** reads the issue body and prepares an assignment.
4. **Engineer** implements the change in a terminal you can watch through Herdr, commits it, and submits the result.
5. **Reviewers** check the commit for requirements, correctness, security, and other concerns. Required fixes go back to the Engineer.
6. **PM** publishes the branch and opens a PR. The label becomes `status:pr-open`.
7. **PR watcher** checks CI, conflicts, and review comments. Problems that need a fix go back to the Engineer.
8. The label becomes `status:ready-to-merge`. **You** review and merge. sushisoup then tries to close the issue.

If sushisoup cannot continue safely, the label becomes `status:blocked`. It tries to post the reason on the issue.

### Trust and write boundaries

Agents do not coordinate directly. Every handoff, review input, and label projection goes through PostgreSQL:

```mermaid
flowchart LR
    You["You (issue contract & final merge)"]
    GH["GitHub (Issue, PR, CI, labels)"]
    Core["sushisoup + PostgreSQL (fenced state)"]

    subgraph Local["Your machine"]
        WT["Git worktree (feat/issue)"]
        Eng["Engineer CLI (via Herdr)"]
        Rev["Reviewer CLIs (OS sandbox: read-only)"]
    end

    You -->|"Issue + status:ready / manual merge"| GH
    GH <-->|"Claim, open PR, project labels, watch CI"| Core
    Core -->|"Assignment / bounded fix"| Eng
    Eng -->|"Read & write commits"| WT
    Eng -->|"engineer-result (HEAD & evidence)"| Core
    Core -->|"SHA-256 bound diff"| Rev
    WT -.->|"Read-only mount"| Rev
    Rev -->|"Contract/bug must-fixes only"| Core
```

## What you need

- macOS or Linux for the runner. Headless `claude`, `opencode`, and `agy`
  require macOS `sandbox-exec` or Linux system `unshare` and `bwrap` with working
  user namespaces. macOS allows Claude's specific `/private/tmp/claude-*` runtime
  paths. For `agy`, macOS allows writes only to scratch, `/dev/null`, and the PTY
  devices it needs. Linux gives `agy` zero writable host mounts.
  Sakana PM and review calls require the Linux sandbox and get zero writable
  host mounts.
  Linux uses a private `/tmp` for runtime files and invocation scratch and
  checks the mounts before startup.
  See [the review sandbox contract](docs/noninteractive-reviews.md#headless-filesystem-sandbox).
- Git, Go 1.27 to build sushisoup, and PostgreSQL 17. Docker and mise are optional for the bundled local database.
- The GitHub CLI (`gh`), logged in with access to the repositories you want to use.
- Herdr with current CLI, server, and agent integrations.
- The coding CLIs you choose, logged in. Defaults use `codex` for most roles and `claude` for the visual and accessibility review lenses. Install both to use the defaults.

See the [operator guide](docs/sushisoup.md) for deployment prerequisites and the [testing guide](docs/testing.md) for contributor tools.

## Set up

1. **Install sushisoup.** Clone this repository and build the initial binary using [Binary and self-update](docs/sushisoup.md#binary-and-self-update). Run the following from the checkout.

   ```sh
   "$HOME/.local/share/sushisoup/bin/sushisoup" init
   export PATH="$HOME/.local/bin:$PATH"
   sushisoup version
   ```

2. **Configure the runner.** Replace `SUSHISOUP_DATABASE_URL` in `~/.config/sushisoup/env` with your PostgreSQL 17 URL. If you use the bundled database, use the credentials and database name in [app/compose.yml](app/compose.yml). Keep the generated runner and machine IDs stable and leave `SUSHISOUP_HERDR_SERVER_MODE=external` for the separate Herdr server below. Keep the file at mode `0600`. It can also hold a Slack webhook. Edit `~/.config/sushisoup/repositories.yml` using [the example](app/config/repositories.example.yml). Each enabled repository needs a base checkout at `<workspace_root>/<default_branch>` or the absolute `main_checkout_path` you configure.
3. **Prepare the database and repositories.** Once PostgreSQL starts, prepare the database and repositories from outside the source checkout.

   ```sh
   sushisoup db migrate
   sushisoup doctor
   sushisoup provision-labels
   ```

4. **Start Herdr and the runner.** Log in to the coding CLIs and install their integrations with `herdr integration install <engine>`. For Codex, trust each repository’s worktrees root in `~/.codex/config.toml`. Run `sushisoup herdr-server` in a separate terminal, then run `sushisoup up`. Both can start from outside the checkout. To keep automatic updates in that setup, set `SUSHISOUP_SOURCE_CHECKOUT` to the absolute sushisoup checkout path in `~/.config/sushisoup/env`. Stop `up` with Ctrl-C or SIGTERM.

For a shorter command in interactive shells, add `alias sushi=sushisoup` to your shell configuration.

For an existing installation, see [Production cutover](docs/sushisoup.md#production-cutover).
If you already run the sushisoup launchd jobs, see [Switch from launchd to sushisoup up](docs/sushisoup.md#switch-from-launchd-to-sushisoup-up).

## Daily use

### Give sushisoup an issue

Put the goal, requested changes, non-goals, acceptance criteria, and required verification in the **issue body**. Then start it with `sushisoup run 'owner/repo#123'` or add `status:ready`. Use either `--base BRANCH` with the command or one `base:<branch>` label to target an existing branch on origin. If you started the runner with `sushisoup up --config PATH`, pass the same `--config PATH` to `sushisoup run`. See [starting a run from the command line](docs/sushisoup.md#starting-a-run-from-the-command-line).

For a read-only source issue or a task from a different repository, preview and approve an [external task run](docs/sushisoup.md#running-a-task-from-another-repository).

The issue body is the work contract. Issue comments are not included in that contract. Edit the body to change requirements; do not rely on a comment to update an assignment already in progress.

### Draft issues from a goal

```sh
sushisoup slice --repo owner/repo --goal "Show a summary of recent runs"
sushisoup slice --repo owner/repo --from-issue 42 --parent 30 --create
```

The default preview runs a read-only planner against the configured base checkout.
Use `--create` to publish the validated drafts and `--parent` to link them under an
open issue. Review the contracts and add `status:ready` manually when each issue
is ready for the runner. See the [slice command guide](docs/sushisoup.md#draft-vertical-slices).

### Read the labels

| Label | Meaning | What you do |
| --- | --- | --- |
| `status:ready` | Waiting to be picked up | Wait |
| `status:in-progress` | Being implemented or reviewed | Wait |
| `status:pr-open` | PR is open; CI and comments are being checked | Follow the PR |
| `status:ready-to-merge` | Automated checks and configured review gates passed | Review and merge |
| `status:blocked` | sushisoup needs help to continue | Read the reason, resolve it, then resume |
| `attention:ci-failed` | Required CI failed on the current PR head | Check progress; sushisoup may repair or retry it |
| `attention:conflict` | The PR conflicts with its base | Check progress; sushisoup may resolve it |
| `attention:review` | The PR needs review attention | Read the comments and any question for you |

Attention labels can appear alongside a status label. Finished and cancelled runs have no status label.

### Change an open PR

Leave an inline review comment on the PR. The watcher checks it against the issue contract before sending required fixes to the Engineer. Optional suggestions do not automatically become work.

By default, PR-comment repairs have one automatic round per run. The repository setting `pr_review_fix_max_rounds` in `~/.config/sushisoup/repositories.yml` controls this allowance. Put related feedback together. See [PR review safety](docs/pr-review-safety.md) for the repair and recovery rules.

### Resume a blocked or cancelled run

Investigate the reason and check any uncertain action before retrying:

```sh
sushisoup resume 'owner/repo#123' --reason 'what you checked'
```

The issue must be open. A cancelled run can resume only if it has no PR and its old workspace is confirmed closed or absent. A cancelled run with a PR needs a new issue. See the [recovery guide](docs/sushisoup.md#resume-a-cancelled-run).

Adding `status:ready` again does not restart a blocked or cancelled run.

### Merge

When the PR is `status:ready-to-merge`, review it and complete any human verification listed in the PR. Merge it yourself; sushisoup never merges for you.

For changes to sushisoup itself, apply new migrations under `app/db/` before merging: use the PR head’s built `sushisoup db migrate`. This keeps the database ready for the self-updated binary. Follow the PR’s deployment instructions too.

## Choose models

Each role has its own engine, model, and effort. Roles include `engineer`, `pm`, `review.standard.<lens>` (such as `review.standard.security`), `review.standard.manager`, `review.lightweight.combined`, and `review.lightweight.manager`.

### Interactive picker

Run this in a terminal:

```sh
sushisoup model-settings
```

- The role table shows each role’s engine, model, and effort. A `*` marks an override.
- Use ↑/↓ and Enter to open a role.
- Type to filter the combined `engine / model` list. Press Enter to choose a model, then choose a supported effort and press Enter to save. You return to the role table.
- Press Alt+← or Alt+→ to read long names on the model and effort screens.
- Choose **Reset to default** at the start of the model list to remove that role’s override and return to the table.
- Esc goes back one screen without saving. At the role table, Esc or `q` exits.

If an engine’s list cannot be loaded, the picker shows a message and leaves the other engines available. Save errors appear on the role table. Both input and output must be terminals; use the subcommands below in scripts.

### Commands

```sh
sushisoup model-settings show
sushisoup model-settings set engineer codex gpt-6.2-sol high
sushisoup model-settings set pm opencode anthropic/claude-haiku-5-5 high
sushisoup model-settings reset engineer
```

Use models and efforts available to your CLI login. `set` accepts an existing catalog choice directly. For a new choice, it asks the CLI for supported models and efforts, then registers and saves the choice together. Invalid choices or a failed lookup leave settings unchanged. An unsupported effort reports the supported choices.

Changes apply to PM steps and review inputs prepared after the change, including future work in a running issue. Already prepared work keeps its settings. An Engineer that has already been bound to a run keeps its model.

To inspect CLI model names, use `codex debug models` or `opencode models`. Claude exposes aliases such as `opus` and `sonnet`; full names already in the catalog also work.

For opencode, run `opencode auth login` before use. Run `herdr integration install opencode` once before using it for Engineer terminals. PM and reviews use stored opencode logins, not API-key environment variables.

With schema version 36 applied, start `agy` and finish its login flow. The
Herdr integration is required for Engineer terminals.

```sh
herdr integration install antigravity-cli
sushisoup model-settings set engineer agy gemini-4-carbon high
sushisoup model-settings set pm agy gemini-4-carbon high
sushisoup model-settings set review.standard.requirements agy gemini-4-carbon high
```

Use `agy models` to see the available models. Use the base name for models with
an effort suffix, and use `default` for fixed-effort models such as
`gemini-pro-orchestrator`.

With schema version 37 applied on Linux, log in through `sakana` and run it
once to populate `$HOME/.sakana/models.json`. Choose an enabled model and
`high` or `xhigh` in the picker, or set it directly.

```sh
sushisoup model-settings set pm sakana fugu-max high
sushisoup model-settings set review.standard.requirements sakana fugu-max xhigh
```

Sakana is unavailable for Engineer. Both discovery and execution use
`$HOME/.sakana`. Custom `SAKANA_HOME` is unsupported.

See [model settings](docs/noninteractive-reviews.md#selectable-model-settings-migration-019) for all commands and details.

## Where things are

| Path | What |
| --- | --- |
| `cmd/sushisoup/` | Binary entry point; services are subcommands |
| `internal/` | Go packages |
| `app/db/` | Database migrations |
| `app/config/` | Repository allowlist and monitor settings |
| `app/provider_tips/` | Extra prompt text per engine |
| `examples/` | launchd and Herdr templates |
| `<workspace_root>/.worktrees/<issue>` | Generated git worktree for an issue |

## More

- [One real run](docs/run-evidence.md): the recorded trace of a run, readable without installing anything.
- [Operator guide](docs/sushisoup.md): services, deployment, and recovery.
- [Noninteractive reviews](docs/noninteractive-reviews.md): review flow and model settings.
- [PR review safety](docs/pr-review-safety.md): how PR comments are judged.
- [Database guide](app/db/README.md): migration procedures.
- [Testing guide](docs/testing.md): contributor verification rules.
- [Agent instructions](app/AGENTS.md): workflow rules for agents working on sushisoup itself.

## Status and support

sushisoup is built primarily for production runs on the maintainer's own repositories and is published as-is under [Apache-2.0](LICENSE). Issues and pull requests are reviewed on a best-effort basis; environment-specific setup troubleshooting is not guaranteed.

### Commercial use and consulting

For help adopting sushisoup in your organization, a paid pilot, or technical advice on agent review gates, write to [uuta.support@gmail.com](mailto:uuta.support@gmail.com). Free support is limited to what is described above.

### Security

Report security vulnerabilities privately through [GitHub Security Advisories](https://github.com/uuta/sushisoup/security/advisories/new) rather than public issues.
