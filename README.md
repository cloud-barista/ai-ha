# AI-HA

> [!NOTE]
> **Prototype.** AI-HA is a prototype. It covers the fixed scenarios listed
> under [Supported environment](#supported-environment), and its CLI, APIs,
> settings and stored data may change between releases. It is not ready for
> production use.

AI-HA is the high-availability framework of
[AI-MCMP](https://github.com/cloud-barista/ai-mcmp), the multi-cloud
management platform for AI semiconductor services. It keeps an AI service
available across cloud instances in two ways:

- **Backup and restore.** An agent on each protected instance streams its
  partitions into a backup repository. A restore boots a new instance into a
  rescue environment, which writes a backup set back onto its disk and leaves
  it ready to boot.
- **Redundancy.** Two instances form an HA group and replicate one data volume
  with DRBD 9. Both report their health; the framework judges the pair, and
  sets up replication, switches roles and fails over through the instances'
  agents, each switch approved by an operator.

A third program, `aiops-agent`, is a concept prototype that diagnoses an HA
group's faults and recommends an action.

## Components

| Program | Runs on | Does | Details |
| --- | --- | --- | --- |
| `aiha-framework` | a central server, with PostgreSQL | The control plane: enrols agents, queues the jobs they carry out, keeps history, judges HA groups. Serves the agents' API and the management API, and is the operators' CLI | [aiha-framework/README.md](aiha-framework/README.md) |
| `aiha-agent` | each protected instance, as root under systemd | Takes backups, reports what the system is made of and how its service is doing, sets up and switches replication on its node | [aiha-agent/README.md](aiha-agent/README.md) |
| `aiha-rescue` | the rescue environment a restore boots into | `aiha-agent` built with `-tags rescue`: claims the restore job and restores the disk. Small enough to download into RAM | [aiha-agent/README.md](aiha-agent/README.md) |
| `aiops-agent` | an operator's machine | Concept prototype: diagnoses an HA group in layers (rules, correlation, LLM inference) and recommends an action without carrying it out | [aiops-agent/README.md](aiops-agent/README.md) |

## How it fits together

The management API is for operators and the AI-MCMP portal
([ai-ui](https://github.com/cloud-barista/ai-ui)); the CLI works on the
framework's database directly.

```text
  operators, portal ─── management API (HTTPS, admin token) ──┐
  operator shell ────── aiha-framework CLI ─────────────┐     │
                                                        ▼     ▼
                                   PostgreSQL ◄──── aiha-framework
                                                          ▲
                        agent API over HTTPS: enrol, long poll, claim, report
                                (every connection is opened by an agent)
              ┌───────────────────────────┬───────────────────┴───────┐
              │                           │                           │
         aiha-agent ◄──── DRBD 9 ────► aiha-agent                aiha-rescue
         HA primary                    HA standby                restore target,
              │                                                  rescue environment
              │ backup stream (tar + zstd)                            ▲
              ▼                                                       │ rclone
         backup repository (S3: AWS or MinIO) ────────────────────────┘
```

- **Backup data never passes through the framework.** Agents write to the
  repository directly and the rescue environment reads from it. The framework
  keeps the repository's credentials encrypted and hands them out only with a
  job an agent has claimed.
- **Agents connect out; the framework never connects in.** An instance opens
  no port to the framework; only an HA pair's two nodes reach each other, for
  replication and for the standby's probe of the primary's service. The
  framework needs one HTTPS port its agents can reach, and agents verify it by
  pinning its certificate's fingerprint or against their CA bundle.
- **The framework calls no cloud API.** Creating the instance a restore boots,
  stopping a failed primary before a failover, and pointing clients at the new
  primary are done by an operator; the framework records them. The code does
  not branch by cloud: nodes are seen only through Linux interfaces (udev,
  systemd, DRBD, `lsblk`).

## Status

As of December 2026.

| Area | State |
| --- | --- |
| Partition backup to an S3 repository (AWS or MinIO), as framework jobs | ✅ implemented |
| Restore onto a new instance built from the same image, through a rescue environment | ✅ implemented — the instance is created by hand with [rescue/aiha-init.sh](rescue/aiha-init.sh), and a person confirms it booted |
| Backup and restore history | ✅ implemented |
| HA groups: registration, health checks, verdicts, events | ✅ implemented |
| Replication setup and teardown, switchover, failover, resume, rejoin | ✅ implemented — tested on AWS, GCP and Azure |
| Management API for agents, systems, backups, restores, jobs, repositories | ✅ implemented |
| Management API for HA groups and incidents | 🔌 routes answer 501; HA groups are run from the CLI |
| AI-assisted fault diagnosis (`aiops-agent`) | 🧪 prototype, with scenario files as input |
| Automatic failover, HA across clouds, creating instances through the AI-MCMP infrastructure frameworks (AI-Infra, AI-Conn), verifying a restored system's boot | ❌ not yet |

## Supported environment

The prototype covers one fixed scenario rather than every configuration.

- **Ubuntu 24.04 on x86_64**, on every node.
- **Secure Boot disabled.** The rescue environment's installer stops when it
  is on, and the DRBD kernel module is an unsigned DKMS build.
- **Backup and restore**: one disk without LVM, with ext4, xfs or vfat
  filesystems. A set is restored onto an instance built from the same image as
  the one it was taken from. The restore boots that instance into SystemRescue
  (tested with 13.02), which runs from memory, so the instance needs at least
  2 GB of it; see [rescue/README.md](rescue/README.md).
- **Redundancy**: two instances of the same size in one region and virtual
  network of one cloud, each with one new, empty data disk; DRBD 9 from LINBIT
  (`drbd-dkms`, `drbd-utils`); one systemd service, optionally with an HTTP
  health path.

## Build

Requires Go 1.26 or later. Every dependency is pure Go, so the binaries are
built statically without cgo.

```sh
make build            # bin/aiha-framework, bin/aiha-agent, bin/aiha-rescue, bin/aiops-agent
make build VERSION=v0.1.0 GOOS=linux GOARCH=amd64
make test             # unit tests
make lint             # golangci-lint
make swag             # regenerate the API document after changing a handler
make help             # every target
```

The PostgreSQL tests run only when `AIHA_TEST_DB_DSN` names a disposable
database; without it they are skipped:

```sh
AIHA_TEST_DB_DSN='postgres://<user>:<password>@127.0.0.1:5432/aiha_test?sslmode=disable' make test
```

## Getting started

1. Run the framework with PostgreSQL, a TLS certificate and a secret key:
   [aiha-framework/README.md](aiha-framework/README.md#setting-up).
2. Issue a registration token on the framework and enrol an agent on each
   instance to protect: [aiha-agent/README.md](aiha-agent/README.md#enrolling-with-the-framework).
3. Register a backup repository and ask for a backup, or register an HA group
   of two enrolled instances and set up its replication:
   [aiha-framework/README.md](aiha-framework/README.md#operating).

## Configuration

Every setting is an environment variable, loaded with viper:

| Prefix | Read by | Template |
| --- | --- | --- |
| `AIHA_FRAMEWORK_*` | `aiha-framework` | [conf/template-setup.env](conf/template-setup.env) |
| `AIHA_AGENT_*`, `AIHA_BACKUP_*` | `aiha-agent` | [conf/template-setup.env](conf/template-setup.env) |
| `AIOPS_*` | `aiops-agent` | [conf/template-aiops.env](conf/template-aiops.env) |

`aiha-rescue` reads none of them: what it needs comes with the restore job.
Copies of the templates hold passwords, keys and tokens once filled in, so
keep them outside the repository with mode 0600.

## Repository layout

```text
aiha-framework/     framework server and CLI
aiha-agent/         agent, and the rescue build (-tags rescue)
aiops-agent/        HA support agent prototype, with its scenarios
config/             settings for the framework and the agent (viper)
conf/               settings templates
deploy/             systemd units for the framework and the agent
pkg/
  api/rest/         framework REST API (Echo), its models and the generated Swagger document
  framework/        framework services: agents, inventory, jobs, repositories, restores, HA
  agent/            agent: framework client, job worker, HA health and replication, rescue, restore
  backup/           backup engine: sources, tar, compression, repositories, metadata
  aiops/            aiops-agent diagnosis and LLM client
  filelock/         file locks shared by concurrent backups
  logging/          zerolog setup
rescue/             restore: instance init script, rescue environment setup, rescue autorun,
                    and how to build the rescue image (rescue/README.md)
```

## API documentation

The REST API contract is the Swagger 2.0 document in
[pkg/api/rest/docs/](pkg/api/rest/docs/), generated from the handlers with
`make swag`.

## Community

AI-HA is developed by the AI-MCMP Community AI-HA Framework Team as one of the
[AI-MCMP](https://github.com/cloud-barista/ai-mcmp) components. Report
problems and suggestions as
[issues](https://github.com/cloud-barista/ai-ha/issues).

## License

Apache License 2.0. See [LICENSE](LICENSE).
