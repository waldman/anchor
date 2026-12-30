# Anchor

Pull-based configuration management daemon. Anchor polls an S3 bucket for a
desired-state Ansible tree, downloads it when the sha changes, and applies it
locally via `ansible-playbook`. Between changes it re-applies the last good tree
on every poll, so manual drift is corrected. No master server. No proprietary
DSL. No lock-in.

```
anchor -config /etc/anchor/anchor.toml
```

**Documentation:** [`docs/`](docs/README.md): design, AWS setup, operations,
cluster members, secrets.

---

## How it works

Anchor follows a three-layer taxonomy:

| Layer | Directory | What it is |
|---|---|---|
| **Role** | `roles/` | Reusable Ansible role. One technology (`nginx`, `postgresql`). |
| **Playbook** | `playbooks/` | Business-layer composition. Assembles roles for a purpose. |
| **Node** | `nodes/<node>.yml` | Machine identity. One file per machine — includes + variables only, no per-node implementation. |

Operators push a new tree to S3 under `commits/<sha>/`, then write the sha to
`current`. On the next poll, every daemon that sees the change downloads the
tree and applies the node's file.

### Drift correction (reconcile)

On every poll where no new sha applies, Anchor re-runs the last successfully
applied tree (`trigger=reconcile`). A file edited or deleted by hand, or a
stopped service, is restored within one `poll_interval`. Like Puppet's run
interval. Set `daemon.reconcile = false` to apply only when the sha changes.

- Only a tree that applied successfully is ever reconciled. A failed new sha is
  retried on the next poll, never promoted.
- A host the canary holds back keeps reconciling the sha it already has.
- If S3 is unreachable, the host keeps reconciling from the tree on disk.
- Each wait between polls gets a random 0–10% extra, so a fleet does not poll
  in lockstep.

**Roles must be idempotent.** With reconcile on, every task runs on every poll.
A `command`/`shell` task without `changed_when` reports `changed` every time
and shows up as drift (`changed_count > 0`) on every reconcile run.

---

## Installation

```bash
curl -fsSL https://raw.githubusercontent.com/waldman/anchor/master/install.sh | bash \
  -s -- \
  --bucket my-fleet-config \
  --node home/production/web_server \
  --region us-east-1
```

Or download a binary directly from [releases](https://github.com/waldman/anchor/releases).

The installer also brings what Anchor needs, if missing: Ansible and `boto3`
from the distro's packages (`apt` or `dnf`, enabling EPEL if `boto3` needs it), and the
[`waldman.anchor`](https://github.com/waldman/ansible-collection-anchor)
collection. It never replaces an Ansible you already have. Other collections your
roles use are yours to install. See [`specs/11_install.md`](specs/11_install.md).

To upgrade a host and keep its config, run the same one-liner with only
`--upgrade` (and `--version <ver>` to pin one); see
[Upgrading](docs/operations.md#installation).

See [install.sh options](#installsh-options) for the full reference.

---

## Quick start

### 1. Create an S3 bucket

```bash
aws s3 mb s3://my-fleet-config
```

### 2. Upload a tree

See [`s3-bucket-example/`](s3-bucket-example/) for a minimal working example.

```bash
SHA=$(git rev-parse --short HEAD)
aws s3 sync s3-bucket-example/commits/example-sha-001/ s3://my-fleet-config/commits/$SHA/
echo "$SHA" | aws s3 cp - s3://my-fleet-config/current
```

### 3. Configure a machine

```toml
# /etc/anchor/anchor.toml
[daemon]
node          = "home/production/web_server"
poll_interval = "5m"

[s3]
bucket = "my-fleet-config"

[aws]
region = "us-east-1"

[state]
dynamodb_table = "fleet-state"
```

### 4. Run

```bash
# Apply once (like puppet agent -t)
anchor -config /etc/anchor/anchor.toml

# Run as a daemon (for systemd)
anchor -config /etc/anchor/anchor.toml --daemon

# Dry run: show what applying would change, change nothing (like puppet --noop)
anchor -config /etc/anchor/anchor.toml --dry

# List this host's node, and remove dead hosts (like puppet node deactivate)
anchor members
anchor forget 8be0d47          # a hostname, or a short id from members
```

`--dry` runs `ansible-playbook --check --diff` once against this host's desired
state (the new sha if the canary admits the host, else the last applied sha),
prints the diff and exits: `0` in sync, `2` would change, `1` error. It writes
no state and cannot be combined with `--daemon`. Ansible's check-mode limits
apply: `command`/`shell` tasks are skipped, and tasks depending on earlier
changes may fail. See [`specs/09_dry_run.md`](specs/09_dry_run.md).

---

## Configuration

Full reference: [`anchor.toml.example`](anchor.toml.example)

| Field | Required | Default | Description |
|---|---|---|---|
| `daemon.node` | yes | — | Node path in S3 tree (`home/production/web_server`) |
| `daemon.poll_interval` | yes | — | Poll interval (`30s`, `5m`, `1h`) |
| `daemon.working_dir` | no | `/var/lib/anchor` | Where sha trees are downloaded |
| `daemon.reconcile` | no | `true` | Re-apply the last good tree on every poll (drift correction). `false` = apply only on sha change |
| `s3.bucket` | yes | — | S3 bucket, optionally with key prefix (`my-bucket/prod`) |
| `aws.region` | yes | — | AWS region |
| `aws.access_key_id` | no | — | Explicit credentials (omit to use instance profile) |
| `aws.secret_access_key` | no | — | Explicit credentials |
| `aws.profile` | no | — | Named AWS profile |
| `state.dynamodb_table` | yes | — | DynamoDB table name for fleet state |
| `state.ttl_days` | no | `15` | Days before stale records are purged |
| `secrets.prefix` | no | — | Passed to Ansible as `anchor_secret_prefix`. See [Secrets](#secrets). Set at install with `--secret-prefix`. |
| `log.level` | no | `info` | `debug` / `info` / `warn` / `error` |
| `log.format` | no | `json` | `json` / `text` |

### S3 bucket with key prefix

```toml
bucket = "my-fleet-config/production"
# resolves to: bucket=my-fleet-config, prefix=production/
```

### Credentials

Anchor uses the standard AWS credential chain by default (IAM instance profile →
environment variables → `~/.aws/credentials`). For non-AWS environments, set
`access_key_id` + `secret_access_key` or `profile` in `[aws]`.

Ansible runs with the same credentials and region, so AWS lookups in roles work without
further setup.

---

## S3 layout

```
s3://<bucket>/
  current                              # active sha — flip this to deploy
  commits/
    <sha>/
      ansible.cfg                      # roles_path = roles:playbooks
      roles/
        <role-name>/                   # standard Ansible role structure
      playbooks/
        <playbook-name>/               # assembles roles for a business purpose
          tasks/main.yml
      nodes/
        <location>/
          <environment>/
            <name>.yml                 # node = single file: imports + vars
      canary/
        <location>/
          <environment>/
            <name>.txt                 # optional — controls who gets this sha
      host_vars/
        <hostname>/
          main.yml                     # per-hostname variable overrides
```

Three concerns, three trees. `nodes/` is pure identity, `canary/` is release
metadata, `host_vars/` is per-machine data.

### Canary deployments

Create `canary/<node>.txt` before flipping `current`:

```
# canary.txt — one hostname or id (7+ hex characters) per line, exact match
web-01.example.com
web-02.example.com
3f9a2c1
```

Absent = all machines apply. Empty = no machines apply (emergency block).
Machines held back keep reconciling their current sha, so their DynamoDB record
shows the previous sha (`skipped` only with `reconcile = false`).

### Host-specific variables

Place variable overrides in `host_vars/<hostname>/main.yml` at the tree root.
Variables only — no tasks, no role includes. Ansible resolves these automatically
because Anchor writes an inventory file containing the real hostname at fetch time.

---

## Fleet state (DynamoDB)

Anchor writes one record per machine to DynamoDB after every run (with
reconcile on, once per poll):

```
id              (PK)   SHA-256 of the host's public key
hostname               web-01.example.com (not unique)
first_run_time         2026-08-01T09:12:44Z (first write of this record)
node                   home/production/web_server
sha                    abc1234def5678
status                 success / failed / skipped
apply_time             2026-08-10T14:23:01Z
duration_s             47
trigger                sha_change / reconcile (absent on skipped)
changed_count          changed=N from the Ansible recap (absent if unknown)
daemon_version         0.1.0
error                  (empty unless failed)
networking             host IPv4 per interface (see below)
ttl                    (auto-purged after ttl_days)
```

Create the table before first use:

```bash
aws dynamodb create-table \
  --table-name fleet-state \
  --attribute-definitions AttributeName=id,AttributeType=S AttributeName=node,AttributeType=S \
  --key-schema AttributeName=id,KeyType=HASH \
  --global-secondary-indexes 'IndexName=node-index,KeySchema=[{AttributeName=node,KeyType=HASH},{AttributeName=id,KeyType=RANGE}],Projection={ProjectionType=ALL}' \
  --billing-mode PAY_PER_REQUEST \
  --region us-east-1
```

Enable TTL on the `ttl` attribute in the AWS console or via CLI.

Drift is a reconcile run that had to change something:
`trigger = reconcile AND changed_count > 0`.

### Networking and cluster membership

Every record carries the host's IPv4 networking, so clustered roles (ZooKeeper,
Kafka, HBase, Ceph) can find the other members of their node:

```
networking:
  ip:      {default: 10.0.1.15,   eth0: 10.0.1.15,   eth1: 192.168.50.15}
  prefix:  {default: 24,          eth0: 24,          eth1: 24}
  network: {default: 10.0.1.0/24, eth0: 10.0.1.0/24, eth1: 192.168.50.0/24}
```

One entry per interface that is up and not loopback (its first IPv4 address,
link-local skipped), plus `default` for the interface of the IPv4 default route.
Collected fresh on every write; a collection error drops the field, never the
run. IPv6, gateway and DNS settings are not published.

The members of a node are the hosts whose record has that `node`, read through
the `node-index` index (see the create-table command above). Roles read them with
the [`anchor_hosts`](https://github.com/waldman/ansible-collection-anchor) lookup
plugin.

A host is a member as long as its record is in the table, that is until
`ttl_days` after its last write, or until `anchor forget` removes it (see
[Removing dead hosts](docs/operations.md#forget)). Keep `reconcile = true` so every
poll renews it.
See [`specs/10_networking.md`](specs/10_networking.md).

---

## Secrets

Anchor does not fetch or manage secrets. Instead, it wires Ansible for
first-class secret retrieval via `amazon.aws.aws_secret` lookups.

Anchor passes these extra-vars to every `ansible-playbook` run:

| Var | Present when | Value |
|---|---|---|
| `anchor_node` | always | `[daemon].node` |
| `anchor_state_table` | always | `[state].dynamodb_table` |
| `anchor_aws_region` | always | `[aws].region` |
| `anchor_secret_prefix` | `[secrets].prefix` is set | `[secrets].prefix` |
| `anchor_host_key` | the host key exists | `/etc/anchor/host.key` |
| `anchor_id` | the host key exists | the host's id, the hash of its public key |
| `anchor_facts_table` | always | `[state].dynamodb_table` + `-facts` |

The recommended convention: **one Secrets Manager secret per node**, named
`<prefix>/<anchor_node>`, valued as a flat JSON object of `UPPER_SNAKE_CASE`
string keys.

```yaml
- name: Load anchor secret bundle
  ansible.builtin.set_fact:
    _anchor_secrets: "{{ lookup('amazon.aws.aws_secret',
                          [anchor_secret_prefix, anchor_node] | join('/')) | from_json }}"
  no_log: true

- name: Render service .env
  ansible.builtin.copy:
    content: |
      {% for k, v in _anchor_secrets.items() %}
      {{ k }}={{ v }}
      {% endfor %}
    dest: /var/lib/myservice/.env
    owner: myservice
    group: myservice
    mode: '0600'
  no_log: true
```

The daemon's IAM identity needs `secretsmanager:GetSecretValue` on
`arn:aws:secretsmanager:<region>:<account>:secret:<prefix>/*`. The
`amazon.aws` Ansible collection must be present on the target; `install.sh` does
not install it.

See [`specs/08_secrets.md`](specs/08_secrets.md) for the full contract:
naming, JSON schema discipline, `no_log` requirement, override escape hatch,
and rotation semantics.

---

## Systemd

```bash
sudo cp systemd/anchor.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now anchor
```

The unit is deliberately unsandboxed: no `ProtectSystem`, `ProtectHome` or
`NoNewPrivileges`. Hardening would apply to the Ansible runs Anchor spawns and
make every apply fail (read-only filesystem). Do not add it back.

`KillMode=mixed` and `TimeoutStopSec=30min` make `systemctl stop` wait for an
in-flight Ansible run (up to 30 minutes) instead of killing it mid-run.

---

## install.sh options

| Flag | Required | Description |
|---|---|---|
| `--bucket` | yes, except with `--upgrade` | S3 bucket (optionally with prefix) |
| `--node` | yes, except with `--upgrade` | Node path (`home/production/web_server`) |
| `--region` | yes, except with `--upgrade` | AWS region |
| `--dynamodb-table` | no | DynamoDB table name (default: `fleet-state`) |
| `--poll-interval` | no | Poll interval (default: `5m`) |
| `--access-key-id` | no | AWS access key |
| `--secret-access-key` | no | AWS secret key |
| `--aws-profile` | no | AWS profile name |
| `--secret-prefix` | no | Secrets Manager prefix, written to `[secrets].prefix` (omitted when not set) |
| `--version` | no | Anchor version to install (default: latest) |
| `--install-dir` | no | Binary install path (default: `/usr/local/bin`) |
| `--setup-systemd` | no | Install and enable systemd service |
| `--upgrade` | no | Upgrade an installed host and keep its config; restarts the `anchor` service if running. Refuses the config flags (`--bucket` to `--secret-prefix`) |

---

## License

MIT — see [LICENSE](LICENSE).
