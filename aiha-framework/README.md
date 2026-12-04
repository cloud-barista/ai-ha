# aiha-framework

> [!NOTE]
> **Prototype.** Part of the AI-HA prototype. Its CLI, API, settings and
> database schema may change between releases.

The AI-HA framework: the control plane of backup, restore and redundancy. It
enrols agents, queues the jobs they carry out and follows each one to its end,
keeps the history and each system's inventory in PostgreSQL, and judges every
HA group from its nodes' health reports.

Agents reach it over HTTPS; it never connects to them. Backup data goes from
the agents to the repository and never through the framework, which hands out
the repository's address and credentials only with a job an agent has claimed.

The same binary is the server (`aiha-framework server`) and the operators' CLI
for everything else.

## Status

| Area | State |
| --- | --- |
| HTTPS server, readiness at `GET /aiha/readyz` | ✅ implemented |
| Agent enrolment: registration tokens (expiry, use count), per-agent tokens, revocation, last seen | ✅ implemented |
| Job queue: long poll, claim, progress, result, leases and timeouts (sweeper), cancel | ✅ implemented |
| Inventory reports, and the automatic choice of the partitions to back up | ✅ implemented |
| Backup repositories: S3 (AWS or MinIO), credentials sealed with AES-256-GCM | ✅ implemented |
| Backup jobs and backup set history | ✅ implemented |
| Restore jobs: created from a backup set, claimed by the rescue agent with a one-time claim token, progress and result | ✅ implemented |
| HA groups: registration, health evaluation, state and verdict, events | ✅ implemented |
| HA operations: replication setup and teardown, switchover, failover, resume, rejoin, acknowledge | ✅ implemented — from the CLI, each switch approved by an operator |
| Management API: systems, agents, registration tokens, inventory, backups, jobs, restores, repositories | ✅ implemented |
| Management API: HA groups, incidents and their history, inventory refresh, backup targets, backup deletion, restore cancel, repository check | 🔌 routes answer 501 |
| Boot verification of a restored system | 🔌 route answers 501; a person checks the boot |
| Creating the restore target instance through the AI-MCMP infrastructure frameworks (AI-Infra, AI-Conn) | ❌ not yet — created by hand with [rescue/aiha-init.sh](../rescue/aiha-init.sh) |
| CLI through the management API | ❌ not yet — the CLI connects to the database directly |

## Requirements

- **PostgreSQL** (tested with 18). The schema is applied by every command as it
  starts, so a new, empty database is enough and there is no migration step.
- **A TLS certificate and key.** The server never listens in plaintext. A
  self-signed certificate is enough: agents pin its fingerprint by default.
- **A secret key file**, 64 hexadecimal digits, which seals what the database
  keeps secret: repository credentials and each HA group's replication secret.
- **An admin token file**, to open the management API. Without one only the
  agents are served.
- **An address agents can reach**, `AIHA_FRAMEWORK_PUBLIC_URL`, such as a port
  forwarded to the server's port (8443 by default).

## Build

```sh
make build            # bin/aiha-framework, with the other binaries
```

## Setting up

Create the certificate, the secret key and the admin token once, in a private
directory:

```sh
mkdir -p ~/aiha && chmod 700 ~/aiha && cd ~/aiha

# Server certificate. Agents pin its fingerprint by default: making a new one
# then cuts off every agent enrolled and every restore job created before.
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
  -days 365 -subj /CN=aiha-framework -keyout framework.key -out framework.crt
chmod 600 framework.key

# Seals the secrets kept in the database. Keep it apart from the database and
# its backups.
( umask 077; openssl rand -hex 32 > secret.key )

# Opens the management API. At least 32 characters.
( umask 077; openssl rand -hex 32 > admin.token )
```

Then write the settings to `~/aiha/framework.env`, mode 0600 since the DSN
holds the database password. Use absolute paths, and keep comments on lines of
their own: systemd's `EnvironmentFile` does not strip a comment after a value.

```sh
AIHA_FRAMEWORK_TLS_CERT=/home/<user>/aiha/framework.crt
AIHA_FRAMEWORK_TLS_KEY=/home/<user>/aiha/framework.key
AIHA_FRAMEWORK_DB_DSN='postgres://aiha:<password>@127.0.0.1:5432/aiha?sslmode=disable'
AIHA_FRAMEWORK_SECRET_KEY_FILE=/home/<user>/aiha/secret.key
AIHA_FRAMEWORK_ADMIN_TOKEN_FILE=/home/<user>/aiha/admin.token
# The https address agents reach the framework at
AIHA_FRAMEWORK_PUBLIC_URL=https://<address>:<port>
```

Run the server from a shell with those settings, and check it from the same
host:

```sh
set -a; . ~/aiha/framework.env; set +a
aiha-framework server

curl -k https://127.0.0.1:8443/aiha/readyz     # {"message":"Service ready"}
```

The server logs the certificate's fingerprint at startup as `certSha256`. There
is no need to copy it anywhere: `agent token issue` and `restore create` print
it with the rest of the values an agent needs. To check that a forwarded port
reaches this server, compare it with what the outside address presents:

```sh
openssl s_client -connect <address>:<port> </dev/null 2>/dev/null \
  | openssl x509 -outform der | sha256sum
```

### As a systemd service

[deploy/aiha-framework.service](../deploy/aiha-framework.service) runs the
server as the unprivileged user `aiha` with the systemd sandbox applied. It
reads its settings from `/etc/aiha/framework.env` and can read nothing under
`/home`, so move the files to `/etc/aiha` and change the paths in
`framework.env` to match:

```sh
# From the repository, after make build
sudo useradd --system --no-create-home --shell /usr/sbin/nologin aiha
sudo install -m 0755 bin/aiha-framework /usr/local/bin/
sudo install -m 0644 deploy/aiha-framework.service /etc/systemd/system/

# The files from above; the service reads them as aiha
sudo install -d -m 0750 -o root -g aiha /etc/aiha
cd ~/aiha
sudo install -m 0600 -o aiha -g aiha framework.crt framework.key secret.key admin.token /etc/aiha/
sudo install -m 0600 framework.env /etc/aiha/      # read by systemd, as root

sudo systemctl daemon-reload
sudo systemctl enable --now aiha-framework
```

The unit does not wait for a database on the same host; add an `After=` on
its unit if there is one. A server that cannot reach the database exits and is
restarted after 10 seconds.

## Configuration

Every setting is an `AIHA_FRAMEWORK_*` environment variable;
[conf/template-setup.env](../conf/template-setup.env) describes each one.

| Variable | Default | Needed for, or what it does |
| --- | --- | --- |
| `AIHA_FRAMEWORK_DB_DSN` | — | Every command. Holds a password: never logged |
| `AIHA_FRAMEWORK_TLS_CERT`, `AIHA_FRAMEWORK_TLS_KEY` | — | `server` |
| `AIHA_FRAMEWORK_SECRET_KEY_FILE` | — | `server`, `repository add`, `repository update-credentials`, `ha setup` |
| `AIHA_FRAMEWORK_PUBLIC_URL` | — | `agent token issue`, `restore create`, and the management API |
| `AIHA_FRAMEWORK_ADMIN_TOKEN_FILE` | — | Opens the management API. Read at startup: restart after changing it |
| `AIHA_FRAMEWORK_CERT_PIN` | `true` | How agents are told to verify the server. `true`: pin the certificate's fingerprint, for a self-signed one. `false`: the CA bundle and the host name in the public URL, for a publicly trusted one |
| `AIHA_FRAMEWORK_PORT` | `8443` | HTTPS port |
| `AIHA_FRAMEWORK_CLAIM_TTL` | `30m` | How long a new restore job accepts its first claim |
| `AIHA_FRAMEWORK_CLAIM_REDELIVERY` | `10m` | How long a claim's response may be fetched again after a lost reply |
| `AIHA_FRAMEWORK_JOB_TTL` | `24h` | How long a backup job waits for its agent |
| `AIHA_FRAMEWORK_JOB_CLAIMED_TIMEOUT` | `5m` | How long a claimed job may go without starting before it is queued again |
| `AIHA_FRAMEWORK_JOB_PROGRESS_INTERVAL` | `10s` | How often agents report while a job runs |
| `AIHA_FRAMEWORK_JOB_LEASE` | `90s` | How long one report keeps a job's lease. At least three progress intervals |
| `AIHA_FRAMEWORK_JOB_SWEEP_INTERVAL` | `30s` | How often timed-out jobs are moved on |
| `AIHA_FRAMEWORK_HA_REPORT_INTERVAL` | `30s` | How often HA nodes report, and how often every group is evaluated. At least 1s |
| `AIHA_FRAMEWORK_HA_STALE_AFTER` | `90s` | When a node counts as silent, and a failure as lasting. At least two report intervals |
| `AIHA_FRAMEWORK_HA_JOB_TTL` | `5m` | How long an HA job waits for its agent |
| `AIHA_FRAMEWORK_CORS_ORIGINS` | — | Browser origins allowed to call the API, comma-separated. Agents do not need it |
| `AIHA_FRAMEWORK_SWAGGER` | `false` | Serve the API document at `GET /aiha/swagger.json` |
| `AIHA_FRAMEWORK_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`; `--log-level` overrides it |

The server refuses to start with timings that would fail healthy agents: a
lease shorter than three progress intervals would lapse on one late report,
and a stale limit shorter than two report intervals would make a healthy node
look silent.

If the secret key is lost, create a new one and enter each repository's
credentials again with `repository update-credentials`. The repositories keep
their IDs, so jobs and backup sets that name them stay valid. An HA group whose
replication secret no longer opens has to be torn down and registered again.

## Commands

The commands other than `server` and `version` work on the database directly,
not through the server, and need the same settings. Run them from a shell that
has loaded the server's environment file, usually on the server's host.
`aiha-framework <command> --help` describes each one in full.

| Command | Does |
| --- | --- |
| `server` | Run the HTTPS server, with the job sweeper and the HA evaluator |
| `agent token issue` | Issue a registration token and print the agent's settings. `--ttl` (30m), `--uses` (1), `--note` |
| `agent token list`, `agent token revoke <tokenId>` | List issued tokens and what is left of them; revoke one |
| `agent list`, `agent revoke <agentId>` | List enrolled agents with their state and when each was last seen; revoke an agent's token |
| `agent inventory <systemId>` | Show a system's partitions and data disks, as its agent reported them, and which partitions a backup would take |
| `repository add` | Register an S3 repository: `--name`, `--provider AWS\|Minio`, `--endpoint`, `--region`, `--bucket`, `--prefix`. Credentials come from `AIHA_REPOSITORY_ACCESS_KEY`, `AIHA_REPOSITORY_SECRET_KEY` and, optionally, `AIHA_REPOSITORY_SESSION_TOKEN` |
| `repository update-credentials <id\|name>` | Replace a repository's credentials, keeping its ID and location |
| `repository list`, `repository get <id\|name>` | Show the repositories, without their credentials |
| `job backup` | Queue a backup of `--system` into `--repository`. Without `--device`, the partitions are taken from the system's inventory |
| `job list`, `job get <jobId>` | Follow jobs: status, the attempt carrying it out, its last report |
| `job cancel <jobId>` | Ask a job to stop. A running job stays `cancelling` until its agent confirms |
| `restore create` | Register a restore job for `--backup-set` and print the values for [rescue/aiha-init.sh](../rescue/aiha-init.sh) |
| `restore get <restoreId\|recoveryId>` | Show a restore job, the step its rescue agent is on and how much it has restored |
| `ha create` | Register an HA group of two enrolled systems |
| `ha list`, `ha status <group>` | Show groups, their state and verdict with its reasons, and each node's latest report |
| `ha events <group>`, `ha transitions <group>` | List a group's state and verdict changes; list its switches with who approved each and why |
| `ha setup <group>`, `ha teardown <group>` | Set up or remove a group's replication through its nodes' agents |
| `ha switchover <group>` | Move the service to the standby, as planned |
| `ha failover <group>` | Promote the standby after you have stopped the failed primary's instance |
| `ha resume <group>` | Start the service again on the primary, without switching roles |
| `ha rejoin <group>` | Bring a fenced node back as the standby |
| `ha acknowledge <group>` | Clear a group's error after checking its nodes |
| `version` | Print the version |

## Operating

### Enrolling an agent

```sh
aiha-framework agent token issue --ttl 30m --note web01
```

This prints four lines for the agent's environment file: the framework's
address, how to verify its certificate, the fingerprint, and the token. The
token is shown once; the database keeps only its hash. Enrol the agent with
them as [aiha-agent/README.md](../aiha-agent/README.md#enrolling-with-the-framework)
describes. Once it runs, `aiha-framework agent list` shows it `online` with the
ID of its system, which every other command refers to.

An agent token is never reissued. To replace one, `agent revoke` it and enrol
the agent again with a new registration token after `aiha-agent reset` on its
host.

### Backing up

Register a repository, with its credentials in the environment rather than on
the command line:

```sh
export AIHA_REPOSITORY_ACCESS_KEY=... AIHA_REPOSITORY_SECRET_KEY=...
aiha-framework repository add --name minio-1 --provider Minio \
  --endpoint https://minio.example:9000 --bucket aiha
```

A repository's location cannot be changed afterwards, since the sets already
written there would be looked for elsewhere; register a new one instead. Then
back a system up:

```sh
aiha-framework agent inventory <systemId>       # what a backup would take
aiha-framework job backup --system <systemId> --repository minio-1
aiha-framework job get <jobId>
```

The system's agent picks the job up on its next long poll. Once it completes,
`job get` shows `Backup set <backupSetId> (completed, …)` in its message.

### Restoring

A restore boots the new instance into a rescue image that you build once and
keep in your own object storage;
[rescue/README.md](../rescue/README.md) explains how.

```sh
aiha-framework restore create --backup-set <backupSetId>
```

This prints the values to fill into
[rescue/aiha-init.sh](../rescue/aiha-init.sh): the recovery ID, the
framework's address, the claim token (shown once) and how to verify the
certificate. The script also names where to download the rescue
image and `aiha-rescue` from. It is the user data of a new instance built from
the same image as the source: it boots the instance into the rescue
environment, where `aiha-rescue` claims the job, then formats the instance's
partitions and restores the set onto them. The first claim has to arrive within
`AIHA_FRAMEWORK_CLAIM_TTL`. Follow it with:

```sh
aiha-framework restore get <restoreId|recoveryId>
```

`awaiting_boot` means the disk is restored. The restored system's boot is not
confirmed by the framework yet. Only a set that a framework backup job
completed can be restored this way: one taken by hand with `aiha-agent backup`
is not known here.

### Running an HA group

An HA group pairs a primary and a standby around one replicated data volume
and the service that runs on it. Register it with each node's new, empty data
disk, as the `/dev/disk/by-id` path that `agent inventory` lists; a kernel name
such as `/dev/sdb` can name another disk after a reboot.

```sh
aiha-framework ha create --name svc \
  --primary <systemId> --primary-address 10.0.1.10 --primary-disk /dev/disk/by-id/<id> \
  --standby <systemId> --standby-address 10.0.2.10 --standby-disk /dev/disk/by-id/<id> \
  --service-unit svc.service --service-port 8000 --health-path /health
aiha-framework ha setup svc
aiha-framework ha status svc
```

Registering configures nothing on the nodes: their agents learn their roles
and what to check from the answer to their next health report. `ha setup`
configures DRBD on the standby, then on the primary, which it promotes,
formats, mounts and starts the service on; the service must be stopped when
setup starts. A disk with a signature is refused, and so is one that holds
data without a signature unless `--overwrite-disk` is given. `ha create
--resource` instead adopts a replication resource set up by hand, which is
monitored but not set up.

A group's **state** decides what may be done next; its **verdict** (`ok`,
`attention`, `error`, with the reasons) is judged anew at every evaluation.

| State | Means |
| --- | --- |
| `registered` | Replication is not set up, or was torn down |
| `configuring` | Replication setup or teardown is under way |
| `syncing` | The standby is catching up with the primary |
| `protected` | In sync, and the service healthy |
| `degraded` | Not fully protected, as when the standby could not take over with current data or a node is fenced |
| `failover_pending` | The primary has been silent or its service down for longer than `AIHA_FRAMEWORK_HA_STALE_AFTER` |
| `switching` | A switchover, failover, resume or rejoin is under way |
| `error` | An operation failed, or both nodes are primary. Check the nodes, then `ha acknowledge` |

Every switch names who approved it:

```sh
# Planned: from protected, with the pair in sync
aiha-framework ha switchover svc --approved-by <name> --reason "maintenance"

# The primary failed: stop its instance yourself first, then
aiha-framework ha failover svc --approved-by <name> \
  --fenced-instance <instance> --fence-method stop --accept-data-loss

# Later, with the old primary's instance started but not its service
aiha-framework ha rejoin svc --approved-by <name>
```

The framework never stops an instance and never repoints clients. A failover
prints when the pair was last seen in sync first, since writes after it may
not have reached the standby; the stopped node stays fenced until `ha rejoin`
brings it back. A rejoin discards nothing: if the fenced node wrote on its own,
it fails, and the split-brain is resolved by hand.

The node requirements are in [aiha-agent/README.md](../aiha-agent/README.md#replication-ha).

## REST API

Everything is served under `/aiha` on the HTTPS port.

| Routes | Called by | Authentication |
| --- | --- | --- |
| `GET /readyz` | orchestrators | none. 200 once ready, 503 while starting |
| `GET /swagger.json` | API clients, with `AIHA_FRAMEWORK_SWAGGER=true` | none |
| `POST /agent/register` | an agent enrolling | the registration token, in the body |
| `GET /agent/jobs`, `POST /agent/jobs/{jobId}/claim\|progress\|result`, `POST /agent/inventory`, `POST /agent/health` | agents | the agent's token, as `Authorization: Bearer` |
| `POST /agent/restore/{recoveryId}/claim` | the rescue agent | the claim token, in the body |
| `POST /agent/restore/{recoveryId}/progress\|result` | the rescue agent | the report token from the claim response, as `Authorization: Bearer` |
| `/systems`, `/agents`, `/registration-tokens`, `/backups`, `/jobs`, `/restores`, `/repositories`, `/ha/…`, `/incidents`, `/history` | operators, the AI-MCMP portal ([ai-ui](https://github.com/cloud-barista/ai-ui)) | the admin token, as `Authorization: Bearer`. Not served at all without `AIHA_FRAMEWORK_ADMIN_TOKEN_FILE` |

```sh
FW=https://127.0.0.1:8443/aiha
AUTH="Authorization: Bearer $(cat ~/aiha/admin.token)"

curl -k -H "$AUTH" $FW/systems
curl -k -H "$AUTH" -H 'Content-Type: application/json' \
     -d '{"repositoryId":"minio-1"}' $FW/systems/<systemId>/backups     # 202, with the job ID
curl -k -H "$AUTH" $FW/jobs/<jobId>
curl -k -H "$AUTH" -H 'Content-Type: application/json' \
     -d '{"backupSetId":"<backupSetId>"}' $FW/restores                 # 202, with the rescue values
```

A 501 answers a route of the contract whose work is not implemented yet, as
listed under [Status](#status). The contract is the Swagger 2.0 document in
[pkg/api/rest/docs/](../pkg/api/rest/docs/), generated from the handlers'
annotations with `make swag`. Each client address is held to 10 requests a
second (bursts of 20), and a request body to 64 KiB.

## Layout

```text
aiha-framework/cmd/     CLI (cobra): server / agent / repository / job / restore / ha / version
config/framework.go     AIHA_FRAMEWORK_* settings (viper)
deploy/                 systemd unit
pkg/api/rest/           Echo server: readyz, the agent routes, the management API (mgmt*.go),
                        token authentication, rate and size limits
  model/                request and response types
  docs/                 generated Swagger 2.0 document
pkg/framework/
  agent/                enrolment, registration and agent tokens, last seen
  inventory/            inventory reports, choosing and checking backup partitions
  job/                  job queue, state machine, leases, sweeper, backup set lookup
  repository/           backup repositories and their sealed credentials
  restore/              restore jobs, claim, report token, progress and result
  ha/                   HA groups, health evaluation, events, setup and switch flows
  secret/               AES-256-GCM sealing of the secrets kept in the database
  token/                random tokens, hashing, constant-time comparison
```

Each package that keeps data has its own `schema.sql`, applied in a fixed order
whenever a command opens the database.
