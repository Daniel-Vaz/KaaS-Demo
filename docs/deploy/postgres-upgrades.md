# Upgrading PostgreSQL

PostgreSQL holds the platform's desired and observed state and its job queue - everything that
outlives a container. Both deployment models run **one** PostgreSQL major, and moving to a newer one
is a change of image tag: the `postgres` container migrates its own data on the next start.

| | Where | Role |
|---|---|---|
| Compose | `image:` of the `postgres` service in [`deploy/compose.yaml`](../../deploy/compose.yaml) | the source (Dependabot tracks it) |
| Helm | `postgres.image` in [`values.yaml`](../../deploy/helm/kaas/values.yaml) | a mirror |

`make release-check` (run by CI on every PR) fails when the two differ. A Dependabot PR for a new
major only edits the compose file, so it stays red until `values.yaml` moves with it.

## Moving to a new major

1. Change the tag in **both** files (or take Dependabot's PR and add the `values.yaml` line).
2. Roll it out while no cluster is being created or changed. The database is away while it migrates, and
   a worker that is stopped meanwhile cannot hand back its work: that cluster then ignores changes for
   about 20 minutes.
   - **Compose:** `make up` (or `make rebuild`) recreates the `postgres` container on the new image.
   - **Helm:** `helm upgrade kaas <chart> --version <new> --reset-then-reuse-values` (Helm 3.14+).
     Plain `--reuse-values` keeps the *previous chart's* `postgres.image`, so the new major never
     arrives; on an older Helm, pass `--set postgres.image=...` instead.
3. Watch it: `make logs` or `kubectl logs statefulset/kaas-postgres`. The upgrade's lines start with
   `kaas-postgres:`, and end with the number of tables whose row counts were verified.

## What happens on start

The container's entrypoint ([`postgres-entrypoint.sh`](../../deploy/helm/kaas/files/postgres-entrypoint.sh),
shared by Compose and the chart) runs before the official image's own:

| The volume holds | It |
|---|---|
| this major's data (`/var/lib/postgresql/<major>/docker`) | starts PostgreSQL - the everyday path |
| no PostgreSQL data at all | lets the image initialise a fresh database |
| an older major's data (or this major's, in an old layout) | migrates it, then starts |
| a newer major's data, or anything ambiguous | refuses - see below |

A migration is a dump and restore:

1. The old major's server binaries are installed from apt.postgresql.org - the package source every
   official image already carries.
2. The old data is started on a private socket and dumped with the new major's `pg_dump`.
3. A fresh cluster is initialised exactly as the image would initialise one, the dump restored into
   it in a single transaction, and every table's row count compared with the source's.
4. Only then is the new data directory moved into place. The source is marked with a
   `KAAS_MIGRATED_TO` file and otherwise left as it was.

An interrupted or failed attempt leaves no new data directory behind, so the next start simply
retries. It never initialises an empty database beside data it could not migrate: an empty store
reads to the reconciler as "no clusters exist", and orphan GC would then destroy every cluster's VMs.

**Requirements**

- **Network:** the host (or pod) must reach `apt.postgresql.org` once, at upgrade time.
- **Disk:** about two to three times the database's size free on the volume while it runs, and the old
  directory stays until you delete it (below).
- **Time:** seconds for a typical lab database. Compose allows 30 minutes before the health check
  counts (`start_period`); the chart's startup probe allows the same.
- **Scope:** only the platform's database is carried. Any other database in the old cluster is a
  refusal, not a silent loss.

Installs of the chart before 0.4.0 kept their data at `pgdata/` on the volume, under PostgreSQL 16;
the first start of a newer chart migrates that too, straight to the current major.

## Rolling back

Pin the previous image (Compose) or the previous chart with `--reset-then-reuse-values` (Helm). The
old data directory is untouched, so it simply opens again - **without** anything written since the
upgrade.

The reverse holds as well: rolling forward again reopens the newer directory as it was when you left
it, without anything written during the rollback. To migrate the rolled-back data instead, delete the
newer major's directory and the old one's `KAAS_MIGRATED_TO` file first.

## Reclaiming the old directory

Once you no longer need the rollback point, delete the old major's directory - it holds a full copy
of the database:

```bash
# Compose: the old major's directory, e.g. 18 after an upgrade to 19
podman compose -f deploy/compose.yaml exec postgres rm -rf /var/lib/postgresql/18
# Helm: likewise, or pgdata/ for an install that started on a chart before 0.4.0
kubectl exec statefulset/kaas-postgres -- rm -rf /var/lib/postgresql/pgdata
```

## When it refuses

A refusal stops the container (it restarts and refuses again), which keeps the platform down until
you act. The log line says which case it is:

| Message | Meaning | Do |
|---|---|---|
| `newer than this image's <major>` | the data is from a newer major - a downgrade | run that major's image, or newer |
| `two unmigrated PostgreSQL <major> data directories` | it cannot tell which one is current | delete the stale one (or give it a `KAAS_MIGRATED_TO` file) |
| `all of it already migrated away` | the current data directory was deleted | restore it, or remove a source's `KAAS_MIGRATED_TO` to migrate from it again |
| `also holds database(s) ...` | the old cluster has databases besides the platform's | move or drop them by hand |
| `could not install postgresql-<major>` | apt.postgresql.org was unreachable | allow the egress once and restart |

*Production would* run a managed PostgreSQL (the chart's `postgres.enabled=false`) and upgrade it with
its own tooling - `pg_upgrade --link` or logical replication - in a planned window.
