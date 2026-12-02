# How to debug Incus

For information on debugging instance issues, see {ref}`instances-troubleshoot`.

## Debugging `incus` and `incusd`

Here are different ways to help troubleshooting `incus` and `incusd` code.

### `incus --debug`

Adding `--debug` flag to any client command will give extra information
about internals. If there is no useful info, it can be added with the
logging call:

    logger.Debugf("Hello: %s", "Debug")

### `incus monitor`

This command will monitor messages as they appear on remote server.

In a cluster, debug messages aren't forwarded between members, use `--target` to monitor a specific member:

    incus monitor --target server01 --pretty --type=logging

## REST API through local socket

On server side the most easy way is to communicate with Incus through
local socket. This command accesses `GET /1.0` and formats JSON into
human readable form using [jq](https://stedolan.github.io/jq/tutorial/)
utility:

```bash
curl --unix-socket /var/lib/incus/unix.socket incus/1.0 | jq .
```

See the [RESTful API](rest-api.md) for available API.

## REST API through HTTPS

{ref}`HTTPS connection to Incus <security>` requires valid
client certificate that is generated on first [`incus remote add`](incus_remote_add.md). This
certificate should be passed to connection tools for authentication
and encryption.

If desired, `openssl` can be used to examine the certificate (`~/.config/incus/client.crt`):

```bash
openssl x509 -text -noout -in client.crt
```

Among the lines you should see:

    Certificate purposes:
    SSL client : Yes

### With command line tools

```bash
wget --no-check-certificate --certificate=$HOME/.config/incus/client.crt --private-key=$HOME/.config/incus/client.key -qO - https://127.0.0.1:8443/1.0
```

### With browser

Some browser plugins provide convenient interface to create, modify
and replay web requests. To authenticate against Incus server, convert
`incus` client certificate into importable format and import it into
browser.

For example this produces `client.pfx` in Windows-compatible format:

```bash
openssl pkcs12 -clcerts -inkey client.key -in client.crt -export -out client.pfx
```

After that, opening [`https://127.0.0.1:8443/1.0`](https://127.0.0.1:8443/1.0) should work as expected.

## Profiling `incusd`

The Go `pprof` profiles of `incusd` are available in two ways:

- Setting `core.debug_address` starts a plain HTTP listener serving them under `/debug/pprof/`.
  It has no authentication, so only bind it to a trusted address.
- The API serves the same profiles under `/internal/debug/pprof/` on every listener, restricted to clients allowed to administer the server.
  This works at any time, over HTTPS, without changing the server configuration.

For example, to save the heap profile of a remote server through the `incus` client and open it locally:

```bash
incus query --raw my-remote:/internal/debug/pprof/heap > heap.pprof
go tool pprof heap.pprof
```

The upstream [`pprof`](https://github.com/google/pprof) tool can also fetch the profiles directly with the client certificate (`go tool pprof` doesn't support client certificates):

```bash
pprof -tls_cert ~/.config/incus/client.crt -tls_key ~/.config/incus/client.key "https+insecure://192.0.2.10:8443/internal/debug/pprof/profile?seconds=30"
```

## Inspecting the locks held by `incusd`

When an instance or storage action appears stuck, the API can list the locks currently held by the server under `/internal/debug/locks`.
As with the profiles, this is restricted to clients allowed to administer the server.

```bash
incus query my-remote:/internal/debug/locks
```

The output has two sections:

- `instance_operations` lists the instances busy with an action (`start`, `stop`, `migrate`, ...), along with the matching API operation when there is one.
- `named` lists the other exclusive locks, mostly those taken by storage, network and image operations, with the number of requests waiting on each.

Every entry includes the time at which the lock was taken.
In a cluster, each member only reports its own locks, add `?target=<member>` to the path to query a specific member.

## Debug the Incus database

The files of the global {ref}`database <database>` are stored under the `./database/global`
sub-directory of your Incus data directory (`/var/lib/incus/database/global`).

Since each member of the cluster also needs to keep some data which is specific
to that member, Incus also uses a plain SQLite database (the "local" database),
which you can find in `./database/local.db`.

Backups of the global database directory and of the local database file are made
before upgrades, and are tagged with the `.bak` suffix. You can use those if
you need to revert the state as it was before the upgrade.

### Dumping the database content or schema

If you want to get a SQL text dump of the content or the schema of the databases,
use the `incus admin sql <local|global> [.dump|.schema]` command, which produces the
equivalent output of the `.dump` or `.schema` directives of the `sqlite3`
command line tool.

### Running custom queries from the console

If you need to perform SQL queries (e.g. `SELECT`, `INSERT`, `UPDATE`)
against the local or global database, you can use the `incus admin sql` command (run
`incus admin sql --help` for details).

You should only need to do that in order to recover from broken updates or bugs.
Please consult the Incus team first (creating a [GitHub
issue](https://github.com/lxc/incus/issues/new) or
[forum](https://discuss.linuxcontainers.org) post).

### Running custom queries at Incus daemon startup

In case the Incus daemon fails to start after an upgrade because of SQL data
migration bugs or similar problems, it's possible to recover the situation by
creating `.sql` files containing queries that repair the broken update.

To perform repairs against the local database, write a
`./database/patch.local.sql` file containing the relevant queries, and
similarly a `./database/patch.global.sql` for global database repairs.

Those files will be loaded very early in the daemon startup sequence and deleted
if the queries were successful (if they fail, no state will change as they are
run in a SQL transaction).

As above, please consult the Incus team first.

### Syncing the cluster database to disk

If you want to flush the content of the cluster database to disk, use the `incus
admin sql global .sync` command, that will write a plain SQLite database file into
`./database/global/db.bin`, which you can then inspect with the `sqlite3`
command line tool.
