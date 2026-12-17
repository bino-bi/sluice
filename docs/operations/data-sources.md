<!-- SPDX-License-Identifier: CC-BY-4.0 -->

# Data sources

A `DataSource` object attaches one database or file store as a catalog. The files live in the policy directory.

## Example

Goal: attach a SQLite file and a DuckDB file, then join them in one query.

```yaml
--8<-- "examples/cross-source-join/policies.d/datasource-shop.yaml:2"
```

```yaml
--8<-- "examples/cross-source-join/policies.d/datasource-ref.yaml:2"
```

```bash
--8<-- "examples/cross-source-join/steps/01-join.sh"
```

```json
--8<-- "examples/cross-source-join/expected/01-join.txt"
```

What happened: `metadata.name` became the catalog name, so the tables are `shop.main.orders` and `ref.main.countries`. Sluice attached both files at start.

`limits.disableCrossCatalog: true` rejects a query on several catalogs with `ACL_REJECTED`. See [Cross-source joins](../cookbook/cross-source-joins.md).

## Types

| `type` | Reads | Fields | Credentials |
|---|---|---|---|
| `sqlite` | A SQLite file | `path` | None |
| `duckdb_file` | A DuckDB file | `path` | None |
| `postgres` | A PostgreSQL database | `connection` | `credentialsRef`: the password |
| `mysql` | A MySQL or MariaDB database | `connection` | `credentialsRef`: the password |
| `s3` | Files in an S3 bucket | `bucket`, `region`, `allowedPaths`, `endpoint`, `format` | `credentialsRef`: JSON with `key_id`, `secret`, `session_token` |
| `http` | Files behind HTTP URLs | `urls`, `format` | `headersRef`: JSON object of headers |
| `motherduck` | A MotherDuck database | `database` | `tokenRef`: the token |
| `synthetic` | Generated rows from the profile of another data source | `synthetic` | `synthetic.seed`: the seed. See [Synthetic data](synthetic-data.md) |

Fields that end in `Ref` take a [secret reference](server-config.md). The files below are validated, but not tested against a real service.

=== "postgres"

    ```yaml
    --8<-- "examples/data-sources/policies.d/datasource-postgres.yaml:2"
    ```

=== "mysql"

    ```yaml
    --8<-- "examples/data-sources/policies.d/datasource-mysql.yaml:2"
    ```

=== "s3"

    ```yaml
    --8<-- "examples/data-sources/policies.d/datasource-s3.yaml:2"
    ```

=== "http"

    ```yaml
    --8<-- "examples/data-sources/policies.d/datasource-http.yaml:2"
    ```

=== "motherduck"

    ```yaml
    --8<-- "examples/data-sources/policies.d/datasource-motherduck.yaml:2"
    ```

- `postgres`, `mysql`: the URL needs a user and a database. The default ports are 5432 and 3306. `mysql` also accepts `mariadb://`.
- `postgres`, `mysql`: the connection needs TLS by default (`sslmode=require`, `ssl_mode=required`). Set `?sslmode=disable` or `?ssl_mode=disabled` in the URL for a server without TLS. The URL takes no other parameter and no password. The password comes from `credentialsRef`.
- `s3`, `http`: each path or URL becomes one view in the schema `main`. Sluice reads nothing else.
- `s3`, `http`: the extension selects the format: `.parquet`, `.csv`, `.json`, `.ndjson`, `.jsonl` or `.xlsx`. `format` sets `parquet`, `csv`, `json` or `xlsx` for every path.
- `s3`: a path in `allowedPaths` can hold `*` or `**`, except for `xlsx`. `**` covers every directory below. A path without `s3://` is a path in `bucket`. A path in another bucket, or with a `.` or `..` segment, stops the start. `endpoint` names an S3-compatible store.
- `http`: no wildcards. Sluice sends the headers only to the URLs in `urls`.
- Two `s3` sources on one bucket need the same `credentialsRef`, `endpoint` and `region`. Two `http` sources need the same `headersRef` when a URL of one starts with a URL of the other. Otherwise the policies do not load. DuckDB keeps the credentials for the whole server and would use one set for both sources.

## Check the files

```bash
--8<-- "examples/data-sources/steps/02-check.sh"
```

```text
--8<-- "examples/data-sources/expected/02-check.txt"
```

The command only reads the files. An invalid file ends it with status 1:

```bash
--8<-- "examples/data-sources/steps/03-check-invalid.sh"
```

```text
--8<-- "examples/data-sources/expected/03-check-invalid.txt"
```

A running server tests every source at start and then every 30 seconds. `GET /v1/ready` counts the healthy sources. `GET /admin/datasources` shows each source with its last error. See [Deployment](deployment.md).

## Limits

- Sluice attaches databases and files read-only. It reads `s3` and `http` data through views. No setting changes this.
- Sluice attaches sources only at start. Restart it after you add or change a `DataSource`. The one exception is a source that failed to attach with `datasources.failFast: false`, see below.
- Sluice reads the credentials of a source at start, and again when it attaches a source that failed to attach. Restart it after you rotate a password, key, header or token.
- All `motherduck` sources need the same `tokenRef`. DuckDB has one MotherDuck token for the whole server.
- A source that fails a check of its type stops the start. Examples: a missing `sqlite` or `duckdb_file` file, `s3` without `region`, `motherduck` without `tokenRef`. `datasource check` and `config validate` miss these errors.
- `datasources.failFast: false` skips such a source, and `GET /v1/ready` does not count it.
- A source that Sluice cannot attach stops the start: a database that is down, or a broken `duckdb_file` file. With `datasources.failFast: false` Sluice starts without it. The source stays unhealthy, so `GET /v1/ready` answers `503`. A query on it fails with `ERR_DATASOURCE_UNAVAILABLE` and the name of the source. Table lists leave its tables out, and a request for its tables fails with the same code.
- Sluice tries again to attach such a source. The first try is after 2 seconds. The pause doubles after each failed try, up to 1 minute. When the source attaches, Sluice opens a new DuckDB instance with all sources and turns the source healthy. Queries run on the old instance until the new one is ready. If a source that works fails on the new instance, Sluice keeps the old one and tries again later.
- An unknown `type` or a missing `connection` of `postgres` or `mysql` stops the start in both modes. `config validate` finds these errors.
- The health test of a `sqlite` source reads the file. A file that is missing or is no database fails it.
- The health test of `postgres` and `mysql` sends `SELECT 1` to the server. A server that goes away is seen by the next health test. Until then, queries on it can fail with `ERR_INTERNAL`.
- The health test of `s3`, `http` and `motherduck` checks only that the catalog is attached. It sends nothing to the bucket, the URLs or MotherDuck. Such a source stays healthy when the service is down, and queries on it fail.
- Sluice reads the column list of a source once, at the first query that needs it, and again after a [reload](hot-reload.md). `schema_pulled_at` of `GET /admin/datasources` shows the time of the last read.
- The column list of a `sqlite`, `postgres` or `mysql` source comes from that source alone. For `duckdb_file`, `synthetic`, `motherduck`, `s3` and `http` sources, DuckDB reads its list of all sources. This read fails while a `postgres` or `mysql` server is down. A healthy source that was read before keeps its last column list. A source read for the first time in that state has no tables until the server is back.
- Some tables of a `sqlite`, `postgres` or `mysql` source are left out of its column list, with a warning in the log. These are tables that DuckDB cannot read. Examples are a MySQL view whose base table is gone and a table in a Postgres schema created after the source was attached.

## See also

- [Server config & secrets](server-config.md)
- [Synthetic data](synthetic-data.md)
- [Configuration reload](hot-reload.md)
- [Policy schema](../reference/policy-schema.md)
