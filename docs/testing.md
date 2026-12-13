# Testing

Use Go 1.27. The unit tier needs a separately started throwaway PostgreSQL 17.
Missing or refused test databases fail DB tests; pure store tests still run.

## Rules 1–4 from #162

1. **Layers.** Only `internal/store` tests open a DB, through `testStore`.
   Services and CLI tests use consumer-owned interfaces and mockery mocks for
   the store, gh, Slack, Herdr and model processes. Adapters use temporary real
   boundaries (executables, HTTP servers or Git repositories). Small hooks stay
   function fields with test closures. Service tests may also use temporary Git
   repositories or fake Git scripts. Test each behavior once at its lowest layer.
2. **Mocks.** Use mockery v3.8.1 from `tools.mod`, the testify template, explicit
   interfaces in `.mockery.yml`, and committed `mocks_test.go` beside each
   interface. CI regeneration must leave a clean tree. Keep one Store interface
   per consumer; use one-method interfaces for external seams, since mockery
   cannot mock function types. The separate tool module protects runtime versions.
3. **Time.** Never wait through production timeouts, polling or grace periods;
   add a duration seam only when needed, with zero retaining the production
   default. Never wait through scripted sleeps or polls of 1 s or more; a child
   may run longer to prove the caller does not wait. Real-clock bounds must be
   at least 5× expected time. Each package has a 2-min timeout. CI warns above
   5 min and stops at 10 min. No new contract scenarios except pr-watcher handover.
4. **DB safety.** Read only `SUSHISOUP_TEST_DATABASE_URL`; never use the ambient live
   DB URL. Store `TestMain` blanks `SUSHISOUP_DATABASE_URL`, `SUSHISOUP_RUNNER_ID`
   and `SUSHISOUP_MACHINE_ID`, along with the corresponding `U_AGENTS_*`
   variables from legacy deployments. Before connecting, parse with `pgx.ParseConfig`
   and allow only `127.0.0.1`, `::1` or `localhost` in Host and every fallback,
   and exactly `sushisoup_test_admin` as Database, including query overrides.
   Connect with that config, then refuse any server with `sushisoup` or `u_agents` in
   `pg_database` before creating anything. Create only `sushisoup_test_tpl_<hex>`
   and `sushisoup_test_<hex>`; drop only exact names recorded as owned. Tests use
   `OpenWithLookup` with explicit test identity. The helper never runs Docker.
   Start your own container without `--network`. Never use port 54329,
   the `sushisoup_default` or legacy `uuter_default` network, the live DB,
   or `~/.u_agents_env.zsh`.

## Local run

Choose a unique hex suffix and random throwaway password (the angle brackets
below are placeholders). Start the container with this one-line command:

```sh
docker run -d --rm --name sushisoup-unit-pg-<hex> --publish 127.0.0.1::5432 -e POSTGRES_DB=sushisoup_test_admin -e POSTGRES_PASSWORD=<random> postgres:17
```

Wait at most 30 seconds for readiness, then take the assigned loopback port:

```sh
for attempt in $(seq 1 30); do
  docker exec sushisoup-unit-pg-<hex> pg_isready -h 127.0.0.1 -U postgres -d sushisoup_test_admin && break
  sleep 1
done
docker exec sushisoup-unit-pg-<hex> pg_isready -h 127.0.0.1 -U postgres -d sushisoup_test_admin
docker port sushisoup-unit-pg-<hex> 5432/tcp
```

Set `SUSHISOUP_TEST_DATABASE_URL` to
`postgres://postgres:<random>@127.0.0.1:<port>/sushisoup_test_admin?sslmode=disable`
without printing it. Run from the repository root:

```sh
env -i HOME="$HOME" PATH="$PATH" SUSHISOUP_TEST_DATABASE_URL="$SUSHISOUP_TEST_DATABASE_URL" go test -count=1 -timeout 2m ./...
go build ./...
go vet ./...
go vet -tags contract ./...
```

The store package applies migrations once to a template and clones a fresh DB
per test. Cleanup closes connections and drops exact owned names. Remove your
container by its exact name when finished:

```sh
docker rm --force --volumes sushisoup-unit-pg-<hex>
```

## Regenerate mocks

```sh
go tool -modfile=tools.mod mockery
go mod tidy
```

Commit the generated mocks and dependency files. CI runs mockery before tests
and fails on any `git status --porcelain` output. Generated mocks are marked
for GitHub and excluded from PR-Agent review via `.pr_agent.toml`.
