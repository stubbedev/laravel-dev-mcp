# Queue

Runs `queue:work` workers per queue group, as many as the backlog needs and
none while idle: one worker per `jobs_per_worker` pending jobs, between `min`
and `max`, scaled down only after `cooldown` polls below the current size. The
backlog is read from the queue's store directly, for the `redis`, `database`,
`beanstalkd` and `sqs` drivers. For `beanstalkd` it is `stats-tube` of each
queue's tube (ready jobs are pending, reserved and delayed jobs as beanstalkd
counts them), on the connection's `host` and `port` (default 11300). For `sqs`
it is GetQueueAttributes of each queue's URL, built as Laravel's `SqsQueue`
does (`prefix`, the queue, `suffix`; a queue given as a URL as it is): the
approximate visible messages are pending, those in flight reserved and those
not due yet delayed. Credentials are resolved as Laravel's `SqsConnector`
does: the `credentials` provider (`ecs`, `instance`), else `key` and `secret`
(with `token`), else the AWS SDK's default chain, which sees the app's
`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`,
`AWS_PROFILE` (or the connection's `profile`), `AWS_CONFIG_FILE` and
`AWS_SHARED_CREDENTIALS_FILE` from its `.env`. The region is the connection's
`region`, else the app's `AWS_REGION`, else the SDK's; `endpoint` points the
client at an emulator such as ElasticMQ or LocalStack.

**Other drivers run fixed workers.** On a driver laraveld has no probe for (a
package's, such as RabbitMQ's), each group runs its `min` workers, at least
one, with no autoscaling and no wake. A worker that exits is replaced, and a
code change still drains every worker and starts fresh ones. `queue` says so once at start; the group's status events (and
`status`, `dev_status` and the `state` tool) show `"scaling": "fixed"`, with no
pending, reserved or delayed counts. `max`, `jobs_per_worker`, `poll` and
`cooldown` have no effect there: a group that sets them gets a warning naming
them, not an error.

**A failover connection runs workers on each connection it lists.** Laravel's
`failover` driver pushes a job to the first connection in its `connections`
that takes it, and `queue:work failover` pops only from the first, so jobs
that failed over would wait forever. laraveld instead runs every group on
each listed connection, as that connection's driver allows (autoscaled, fixed,
or none for `sync` and the like), with workers started as `queue:work
<connection>`; a group without `queues` listens on that connection's own
default queue. Each runs as the part `queue:<group>:<connection>` (`--only
queue:<group>` still selects all of them), so `status` shows the expansion,
and `laraveld config` lists it under `queue.routes`. A connection listed twice
runs once; a loop of failover connections is an error.

**Some drivers need no worker.** `sync` runs each job as it is pushed, `null`
discards it, `deferred` runs it after the response is sent and `background` in
a PHP process started after the response. On such a connection (or one named
`null`, which Laravel resolves to the `null` driver without config) `up` plans
no queue part, `queue` exits 1 saying why, and doctor's backlog check reports
that no worker is needed.

Without group names it runs every group of `laraveld.yaml`, or one group
`default` on the connection's default queue. Every group setting is a flag
too, its key with `-` for `_` (`--queues`, `--jobs-per-worker`, `--max-time`,
…); any of them defines one ad-hoc group instead, with the settings it does
not give at their defaults, so a one-off run needs no `laraveld.yaml`. A code
change drains every
worker: each finishes its current job and a fresh one takes over. SIGTERM sends
SIGTERM to every worker, waits `--grace` (30s) and kills what is left.

```sh
laraveld queue
laraveld queue default mail
laraveld queue --queues high,default --max 3
laraveld queue --queues transcode --timeout 1h --memory 512
laraveld queue --verbose
```

A group with `verbose: true` starts its workers with `queue:work -v`, so each
job line names its id, connection and queue, and memory when it finishes.

**A group can read its queues from a JSON file.** `queues_from:
<file>#<pointer>` takes the group's queues from the array of strings at the
JSON pointer (RFC 6901: `~1` for `/`, `~0` for `~` in a key) of a file
relative to the app root, so an app that keeps its queue lists elsewhere has
one source of truth:

```json
{"queues": {"big": ["high", "default", "export"], "small": ["mail"]}}
```

```yaml
queue:
  groups:
    big:
      queues_from: package.json#/queues/big
      max: 4
    small:
      queues_from: package.json#/queues/small
```

The file is read each time the configuration is, so everything that reads the
queue groups (`queue`, `up`, doctor's backlog check, the MCP tools) gets the
resolved queues, and `laraveld config` shows them as `queues` next to
`queues_from`. A missing file, invalid JSON, a pointer to nothing, a value
that is not a non-empty array of strings or a name with a comma is an error
naming the group's `queues_from`, as is setting `queues` too. `--queues-from`
does the same for an ad-hoc group.

**Horizon's supervisors become queue groups.** When `laravel/horizon` is in
`composer.lock` and `laraveld.yaml` defines no `queue.groups`, every
supervisor of `config/horizon.php`, merged over
`vendor/laravel/horizon/config/horizon.php` as Horizon's service provider
merges it (that file alone when the config is not published), for the app's
environment (`app.env`) is a
group of the same name: `environments.<env>` merged over `defaults` as Horizon
merges them, or `defaults` alone when no environment matches (Horizon itself
starts nothing then). An environment key may be a `*` pattern; the exact key
wins, and two matching patterns are an error. The file is read statically, without booting the app.
`queue` becomes `queues`, `maxProcesses` `max`, `minProcesses` `min`, and
`memory`, `tries`, `timeout`, `sleep` and `maxTime` keep their meaning
(`processes`, `max_processes` and the other snake_case spellings Horizon
accepts work too); a supervisor's `connection` is the queue connection unless
`queue.connection` sets one. A key a supervisor leaves out keeps laraveld's
default, so `minProcesses` is 0 rather than Horizon's 1 and idle groups still
scale to zero. A supervisor with `maxProcesses` 0 is skipped, as Horizon skips
it. Everything else is ignored: `balance`, `autoScalingStrategy`,
`balanceMaxShift` and `balanceCooldown` (laraveld scales each group on its own
backlog with `jobs_per_worker` and `cooldown`), `maxJobs`, `rest`, `backoff`,
`nice`, `force` and `workersName`. Supervisors on more than one connection are
an error, since one `queue` runs one connection; define `queue.groups` then.
The error fails only `queue`, the queue parts of `up` (`up --except queue`
still runs) and doctor's backlog check; `serve`, `ws` and `run` are unaffected,
and `laraveld config` shows it under `queue.error`.
Without either file the default group applies. `laraveld config`
shows the derived groups with `detected_from` naming the files they came
from; any
`queue.groups` in `laraveld.yaml` replace them all.

**Redis wakes idle groups at once.** With the `redis` driver, `queue` subscribes
to the keyspace notifications of the queue keys, so a push starts the first
worker within a fraction of a second instead of at the next poll; idle groups
then read their backlog only every 30 seconds, as a safety net. For that it
reads `notify-keyspace-events` with `CONFIG GET` and, when `K`, `l` or `z` is
missing, adds them with `CONFIG SET` (keeping the flags already set). This
changes the running server's configuration, not `redis.conf`, and only while
laraveld needs it: each laraveld that turns the flags on records the value it
found in a claim under `$XDG_STATE_HOME/laraveld/claims/<run_id>/`, named by
the `run_id` that `INFO server` reports, so `localhost` and `127.0.0.1` count
as one server, and on a clean exit the last laraveld still claiming that
server sets `notify-keyspace-events` back to that value, as long as it still
holds what laraveld set. If someone else changed it meanwhile, laraveld leaves
it as they set it and says so. The claim of a laraveld that crashed is taken
over by the next one to use the server, whose clean exit restores the value; a
claim records when its laraveld started, so a later process that reuses the
pid does not keep it alive. A server's claim directory is removed once no
laraveld claims it, and a server restarted since it was claimed has lost the
setting anyway: its claim is dropped. Where `CONFIG` or `INFO` is refused
(managed Redis, ACLs), `queue` prints one line naming the setting to enable
and polls instead. `--no-wake`, or `"queue": {"wake": false}`, turns it off
and leaves the server's configuration alone. The `database` driver always
polls.

**Redis Cluster works too.** When the queue's redis connection is not under
`database.redis` but under `database.redis.clusters` (a list of seed nodes,
optionally with their own `options`), as Laravel resolves it, laraveld learns
the slot layout with `CLUSTER SLOTS`, follows `MOVED` and `ASK` redirects, and
reads the backlog with one `MULTI`/`EXEC` per hash slot, pipelined per primary;
name queues with a hash tag such as `{default}`, as Laravel's own cluster
support requires, to keep a queue's keys in one slot. The wake subscribes to,
and claims `notify-keyspace-events` on, every primary, since keyspace
notifications are node-local. With PhpRedis the credentials are
`options.password` (a password or a `[username, password]` pair); with Predis
the nodes' own, and only with `options.cluster` set to `redis`: Predis's
client-side sharding is refused with an error.

**Redis connections are read as Laravel reads them.** A connection's `url`
(`redis://user:password@host:port/database?prefix=...`) is parsed over its
other settings, a unix socket is reached through `scheme: unix` with `path`
(Predis) or a `host` that is a socket path (PhpRedis), and the key prefix is
the connection's `prefix`, else its own `options.prefix`, else
`database.redis.options.prefix`; for a cluster, its merged `options`. PhpRedis
ignores a prefix PHP counts as empty, such as `"0"`; Predis does not. A
configured connection takes nothing from the `REDIS_*` variables its config
does not read itself; they name the server only when the app configures no
such connection. laraveld connects over plain TCP or a unix socket only: a
`tls` or `rediss` connection, or a PhpRedis stream `context`, is refused with
an error.

**FrankenPHP as worker binary needs `GODEBUG=asyncpreemptoff=1`.** With
`queue.worker` (or `php`, or `LARAVELD_PHP`) set to a `frankenphp` command such
as `["frankenphp", "php-cli", "artisan"]`, Go's preemption signals keep waking
the thread parked in PHP, and an idle worker burns a whole core. `queue` adds
`asyncpreemptoff=1` to `GODEBUG` for every worker whose command is `frankenphp`,
unless `GODEBUG` already sets `asyncpreemptoff`. If you start FrankenPHP workers
yourself and see one at 100% CPU while idle, set
`GODEBUG=asyncpreemptoff=1` on them.

**Workers' output is visible.** `up` and `queue` print it live, prefixed with
the part name (`queue:<group>`) when more than one part writes, and every part
keeps its newest 2 MiB; `laraveld logs queue -f` follows every queue group,
`laraveld logs queue:<group> -f` one. On a clean exit the logs are removed with
the rest of the runtime directory.

## Running under a process manager

A process manager that starts `queue` on a Redis push and stops it after a
quiet spell sees no keyspace write while a long job runs, nor when a delayed
job falls due. Ask `laraveld status --busy` before stopping it: it exits 0
while any queue group has workers or pending, reserved or delayed jobs (or a
failed probe), and 1 when none has, also when nothing runs (see
[Commands](commands.md#status-logs-restart-stop)). With treeman:

```yaml
services:
  queue:
    run: vendor/bin/laraveld queue --grace 10m
    with: octane
    wake: {redis: {db: "{slug_redis_queue}", keys: "app-{slug}:queues:*"}}
    busy: vendor/bin/laraveld status --busy
    idle: 10m
    stop: 11m
```

A group that has only delayed jobs keeps `queue` running with no workers,
which costs nothing; stopping it would strand them. A fixed group always has
its workers, so it never lets `queue` stop.
