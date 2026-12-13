# Disposable PostgreSQL test volume cleanup

The test setup in [the testing guide](testing.md) creates a disposable
`sushisoup-unit-pg-*` container with `docker run --detach --rm`. Remove it by
its recorded name after the tests:

```sh
rtk docker rm --force --volumes <exact-temporary-container-name>
```

The `--volumes` flag removes the anonymous PGDATA volume attached to that
specific disposable container. It does not authorize cleanup of any other
container or volume.

## Recovering a confirmed leaked anonymous test volume

Only remove a volume after positively identifying it as an anonymous PGDATA
volume created by one of these disposable test containers. Record the exact
fixture container ID/name and inspect its mounts while it still exists:

```sh
rtk docker inspect <exact-fixture-container-id-or-name>
rtk docker volume inspect <exact-anonymous-volume-id>
```

If the container has already disappeared, use retained verification evidence
that directly binds the anonymous volume ID to that exact fixture container.
Before removal, confirm the volume is not mounted by any current container:

```sh
rtk docker ps --all --filter volume=<exact-anonymous-volume-id> --format '{{.ID}} {{.Names}}'
```

The command must return no containers. Then remove only the explicitly verified
volume ID:

```sh
rtk docker volume rm <exact-anonymous-volume-id>
```

Never remove the sushisoup Compose volume `sushisoup_sushisoup_pgdata`, the
legacy production volume `uuter_u_agents_pgdata`, any volume mounted by a
container, or a volume identified only by age or appearance. Do not use `docker compose down
--volumes`, `docker volume prune --all`, or any other broad teardown/pruning
command for test cleanup. If positive identification is unavailable, leave the
volume in place and investigate rather than guessing.
