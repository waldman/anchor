# Anchor — Operations

Deployment, configuration, and day-two runbook.

---

<a name="prerequisites"></a>
## Prerequisites

- **AWS credentials** with read access to the S3 bucket and write access to DynamoDB.
  Typically an IAM user with access key/secret (see [AWS setup](#aws-setup)).
  EC2 instance profiles also work if the machine runs on AWS.
- **Ansible** at the system level (`ansible-playbook` on `$PATH`), 2.14 or newer.
  `install.sh` installs it if missing.
- **`hostname -f`** must return the machine's fully-qualified hostname — Anchor
  uses this for canary matching, `host_vars/` and the `hostname` in DynamoDB
  records. It need not be unique: hosts are keyed by [id](identity.md).

---

<a name="installation"></a>
## Installation

**One-liner (recommended):**

```bash
curl -fsSL https://raw.githubusercontent.com/waldman/anchor/master/install.sh | bash \
  -s -- \
  --bucket my-fleet-config \
  --node home/production/web_server \
  --region us-east-1 \
  --secret-prefix anchor \
  --setup-systemd
```

`--setup-systemd` installs and enables the systemd unit. Omit it to skip the
service.

Besides Anchor and its config, the installer brings what Anchor needs:

- **Ansible and `boto3`**, from `apt` or `dnf`, only if missing. An existing Ansible
  is never replaced. On AlmaLinux and Rocky it enables EPEL if `boto3` is missing.
- **The `waldman.anchor` collection**, which [finds the hosts of a node](peers.md)
  and [hands values between hosts](facts.md).

Collections that only your roles use (`amazon.aws`, `ansible.posix`, ...) are **not**
installed. Install them on each host, into a path every user sees:

```bash
sudo ansible-galaxy collection install amazon.aws ansible.posix \
  -p /usr/share/ansible/collections
```

`--secret-prefix` (v0.3.2+) writes `[secrets].prefix`, which nodes following the
[secrets convention](secrets.md) need. Omit it only if the tree uses no secrets.
Installing writes `anchor.toml` from the flags, every time: a second install
replaces the file, hand-added sections included. To keep it, upgrade instead
(below).

**Manual install:**

Install Ansible, `boto3` and the collections yourself. Download the binary from [releases](https://github.com/waldman/anchor/releases),
place it in `/usr/local/bin/anchor`, write config at `/etc/anchor/anchor.toml`,
and install the systemd unit:

```bash
sudo cp systemd/anchor.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now anchor
```

The unit is deliberately unsandboxed. Do not add `ProtectSystem`,
`ProtectHome` or `NoNewPrivileges`; see
[Unsandboxed systemd unit](architecture.md#unsandboxed-unit).

**Upgrading:** `--upgrade` installs a newer Anchor and the pinned collection
and keeps `anchor.toml`, the host key and the local state as they are:

```bash
curl -fsSL https://raw.githubusercontent.com/waldman/anchor/master/install.sh | bash \
  -s -- --upgrade --version 0.5.0
```

- **Omit `--version`** for the latest release.
- **It needs an installed host**: without `/etc/anchor/anchor.toml` it stops
  before changing anything.
- **Config flags are refused** (`--bucket`, `--node`, credentials, ...). To change
  the config, edit the file or install again.
- **The service restarts at the end** if it is running, so the new version takes
  over at once. The stop waits for a run in flight, up to 30 minutes. Not running
  as a service: a warning, restart it yourself.
- **`--setup-systemd`** also rewrites the unit.

Hosts installed with `--setup-systemd` before **v0.3.1** have a sandboxed unit
that blocks every apply; `install.sh --upgrade --setup-systemd` fixes them. A manual
`anchor.service.d/override.conf` with `ProtectSystem=no` / `ProtectHome=no`
becomes redundant and can be removed.

**Upgrading from v0.3.x to v0.4.0:**

- **Reconcile is on by default.** After the upgrade every host re-applies its tree
  on every tick and reverts manual changes. Set `[daemon].reconcile = false`
  first on any host where hand edits must survive.
- **Re-run with `--setup-systemd`** to get `KillMode=mixed` and
  `TimeoutStopSec=30min`; without them `systemctl stop` still kills an
  in-flight run (see [Shutdown](architecture.md#shutdown)).
- **The first tick re-applies `current`** as a `sha_change` run: trees
  downloaded by older versions carry no `current/.anchor_sha`, so the daemon
  starts with no known applied sha. Harmless on idempotent roles.
- **Add the `node-index` index** to the table before roles use `anchor_hosts`
  (see [Existing table](#aws-setup)). The daemon itself runs without it.

**Upgrading to v0.5.0** (the host key):

- **Each host creates `/etc/anchor/host.key`** on its first start after the upgrade
  and publishes `public_key` after its next run. No configuration changes.
- **Do not bake the key into images.** Delete `/etc/anchor/host.key` before taking an
  image, or every clone shares one key (see [The host key](facts.md#host-key)).
- **Create the facts table and grant its permissions** (below) before roles use
  [`anchor_facts`](facts.md). The daemon itself never touches it.

**Upgrading to v0.6.0** (host identity, [identity.md](identity.md#upgrading)):

- **Recreate the state table** with `id` as its key and `node-index` sorted by `id`
  (below), and **empty the facts table**. DynamoDB cannot change a key in place.
- **Permissions:** the daemon writes its record with `UpdateItem`, not `PutItem`.
- **Upgrade the daemon and the collection (v0.3.0) together.** Roles that use
  `anchor_facts` or pick a first host need the changes in
  [identity.md](identity.md#upgrading).
- Records come back on each host's next run; values on each saving host's next run.

---

<a name="aws-setup"></a>
<a name="iam"></a>
## AWS setup

Anchor needs a bucket, a DynamoDB table, and permissions; roles that hand values
between hosts also need the facts table. The names below (`my-fleet-config`,
`fleet-state`) are examples.

### Bucket

Any private S3 bucket. Turn on versioning, so an overwritten tree can be
recovered. The bucket's name goes in `[s3].bucket`.

### Table

One table, keyed by `id` (the hash of each host's public key, see
[identity.md](identity.md)), with TTL on the `ttl` attribute and the `node-index`
index. The index is what [`anchor_hosts`](peers.md) reads; without it the daemon
still runs, but that lookup fails.

**New table:**

```bash
aws dynamodb create-table \
  --table-name fleet-state \
  --attribute-definitions AttributeName=id,AttributeType=S AttributeName=node,AttributeType=S \
  --key-schema AttributeName=id,KeyType=HASH \
  --global-secondary-indexes 'IndexName=node-index,KeySchema=[{AttributeName=node,KeyType=HASH},{AttributeName=id,KeyType=RANGE}],Projection={ProjectionType=ALL}' \
  --billing-mode PAY_PER_REQUEST \
  --region us-east-1

aws dynamodb update-time-to-live \
  --table-name fleet-state \
  --time-to-live-specification Enabled=true,AttributeName=ttl \
  --region us-east-1
```

**Existing table** (keyed by `hostname`, created for v0.5.0 or older). A key
cannot be changed in place: delete the table and create it as above. Records come
back on each host's next run.

**Terraform** (AWS provider 5.x):

```hcl
resource "aws_dynamodb_table" "fleet_state" {
  name         = "fleet-state"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "id"

  attribute {
    name = "id"
    type = "S"
  }

  attribute {
    name = "node"
    type = "S"
  }

  global_secondary_index {
    name            = "node-index"
    hash_key        = "node"
    range_key       = "id"
    projection_type = "ALL"
  }

  ttl {
    attribute_name = "ttl"
    enabled        = true
  }
}
```

Changing `hash_key` on a table Terraform already manages replaces it, which is
what the v0.6.0 upgrade needs. Any other change should plan as an in-place update:
a replacement deletes every record.

<a name="facts-table"></a>
### Facts table

Only for roles that use [`anchor_facts`](facts.md). Its name is the state table's
plus `-facts`, keyed by `reader` (the reading host's id) and `fact`, with no TTL
(copies live until their saving host deletes them):

```bash
aws dynamodb create-table \
  --table-name fleet-state-facts \
  --attribute-definitions AttributeName=reader,AttributeType=S AttributeName=fact,AttributeType=S \
  --key-schema AttributeName=reader,KeyType=HASH AttributeName=fact,KeyType=RANGE \
  --billing-mode PAY_PER_REQUEST \
  --region us-east-1
```

```hcl
resource "aws_dynamodb_table" "fleet_state_facts" {
  name         = "fleet-state-facts"
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "reader"
  range_key    = "fact"

  attribute {
    name = "reader"
    type = "S"
  }

  attribute {
    name = "fact"
    type = "S"
  }
}
```

### Permissions

Two identities. How they are given out (one IAM user for the fleet, one per
host, an instance role) is your decision; the permissions are the same.

**Daemon** (every host). The Ansible runs use the same credentials:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "ReadTrees",
      "Effect": "Allow",
      "Action": ["s3:GetObject", "s3:ListBucket"],
      "Resource": [
        "arn:aws:s3:::my-fleet-config",
        "arn:aws:s3:::my-fleet-config/*"
      ]
    },
    {
      "Sid": "WriteFleetState",
      "Effect": "Allow",
      "Action": ["dynamodb:UpdateItem", "dynamodb:GetItem", "dynamodb:DeleteItem", "dynamodb:DescribeTable"],
      "Resource": "arn:aws:dynamodb:us-east-1:123456789012:table/fleet-state"
    },
    {
      "Sid": "FindNodeHosts",
      "Effect": "Allow",
      "Action": "dynamodb:Query",
      "Resource": "arn:aws:dynamodb:us-east-1:123456789012:table/fleet-state/index/node-index"
    },
    {
      "Sid": "ReadPublicKeys",
      "Effect": "Allow",
      "Action": "dynamodb:BatchGetItem",
      "Resource": "arn:aws:dynamodb:us-east-1:123456789012:table/fleet-state"
    },
    {
      "Sid": "HandFacts",
      "Effect": "Allow",
      "Action": [
        "dynamodb:Query", "dynamodb:GetItem", "dynamodb:PutItem",
        "dynamodb:DeleteItem", "dynamodb:BatchWriteItem"
      ],
      "Resource": "arn:aws:dynamodb:us-east-1:123456789012:table/fleet-state-facts"
    },
    {
      "Sid": "ReadNodeSecrets",
      "Effect": "Allow",
      "Action": "secretsmanager:GetSecretValue",
      "Resource": "arn:aws:secretsmanager:us-east-1:123456789012:secret:anchor/*"
    }
  ]
}
```

- `ReadTrees`: poll `current` and download trees.
- `WriteFleetState`: write the host's record after each run; `DeleteItem` is for
  [`anchor forget`](#forget).
- `FindNodeHosts`: the [`anchor_hosts`](peers.md) lookup, and the
  [`anchor_facts`](facts.md) module finding its readers.
- `ReadPublicKeys`, `HandFacts`: only for roles that use [`anchor_facts`](facts.md).
- `ReadNodeSecrets`: only for trees that follow the [secrets convention](secrets.md),
  with `[secrets].prefix = "anchor"`.

**Publisher** (CI or the operator who pushes trees):

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:ListBucket"],
      "Resource": [
        "arn:aws:s3:::my-fleet-config",
        "arn:aws:s3:::my-fleet-config/*"
      ]
    }
  ]
}
```

Whoever can write the bucket controls every host. Guard this identity more
closely than the daemon's.

---

<a name="config-reference"></a>
## Configuration reference

Default path: `/etc/anchor/anchor.toml`

```toml
[daemon]
node          = "home/production/web_server"   # required; location/environment/name
poll_interval = "5m"                           # required; e.g. 30s, 5m, 1h
working_dir   = "/var/lib/anchor"              # optional; default: /var/lib/anchor
reconcile     = true                           # optional; default: true (drift correction)

[s3]
bucket = "my-fleet-config"                     # required; name or name/prefix

[aws]
region = "us-east-1"                           # required
# access_key_id     = ""                       # optional; prefer instance profile
# secret_access_key = ""                       # optional
# profile           = ""                       # optional; named profile

[state]
dynamodb_table = "fleet-state"                 # required
ttl_days       = 15                            # optional; default: 15

[secrets]
prefix = "anchor"                              # optional; enables the SM lookup convention

[log]
level  = "info"                                # optional: debug/info/warn/error
format = "json"                                # optional: json/text
```

**S3 bucket with prefix:**

```toml
bucket = "my-fleet-config/production"
# resolves to: bucket=my-fleet-config, key prefix=production/
```

**Poll interval guidance:** with reconcile on, `poll_interval` is both deploy
latency and drift-correction latency, and every tick is a full playbook run plus
one DynamoDB write. Ticks never overlap: the next wait starts after the run
finishes (see [Architecture §concurrency](architecture.md#concurrency)), so a
cycle lasts run time + `poll_interval` + up to 10% splay. `5m` suits most hosts;
go longer for slow playbooks.

---

<a name="pushing-a-commit"></a>
## Pushing a commit to S3

Standard deploy workflow:

```bash
SHA=$(git rev-parse --short HEAD)

# 1. Upload the tree (safe — not live yet)
aws s3 sync path/to/ansible-tree/ s3://my-fleet-config/commits/$SHA/

# 2. Make it live (atomic from daemon perspective)
echo "$SHA" | aws s3 cp - s3://my-fleet-config/current
```

Daemons that poll between steps 1 and 2 see the old SHA and continue unchanged.
Only after step 2 does any daemon begin applying the new tree.

**Verify the active SHA:**

```bash
aws s3 cp s3://my-fleet-config/current -
```

**S3 bucket structure:**

```
s3://<bucket>/
  current                              # active sha — flip this to deploy
  commits/
    <sha>/
      ansible.cfg                      # roles_path = roles:playbooks
      inventory                        # written by daemon at fetch time
      roles/
        <role-name>/
      playbooks/
        <playbook-name>/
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

Three concerns, three top-level trees. `nodes/` is pure identity, `canary/` is
release metadata, `host_vars/` is per-machine data.

---

<a name="canary-rollouts"></a>
## Staged rollouts with canary

`canary/<node>.txt` (top-level tree, sibling to `nodes/`) controls who applies a given SHA.

| State | Effect |
|---|---|
| File absent | All machines apply |
| File present, empty | No machines apply |
| File present, non-empty | Only listed hosts apply: by hostname, or by id or a prefix of 7+ characters ([identity.md](identity.md#canary)) |

**Staged rollout procedure:**

```bash
SHA=$(git rev-parse --short HEAD)

# 1. Upload tree with canary — only web-01 will apply
cat > /tmp/canary.txt <<EOF
web-01.example.com
EOF

aws s3 sync path/to/ansible-tree/ s3://my-fleet-config/commits/$SHA/
aws s3 cp /tmp/canary.txt \
    s3://my-fleet-config/commits/$SHA/canary/home/production/web_server.txt

# 2. Flip current — only web-01 picks it up
echo "$SHA" | aws s3 cp - s3://my-fleet-config/current

# 3. Validate (check DynamoDB — see Fleet visibility below)
# 4. Add more hosts or remove canary.txt entirely for full rollout
aws s3 rm s3://my-fleet-config/commits/$SHA/canary/home/production/web_server.txt
```

While the canary holds them back, the other hosts keep reconciling the sha they
already have: their records show the previous sha with `trigger=reconcile`
(`skipped` only with `reconcile = false`).

**Emergency halt** (block all machines on active SHA):

```bash
CURRENT_SHA=$(aws s3 cp s3://my-fleet-config/current -)
# Write empty canary.txt
> /tmp/canary-empty.txt
aws s3 cp /tmp/canary-empty.txt \
    s3://my-fleet-config/commits/$CURRENT_SHA/canary/<location>/<env>/<name>.txt
```

---

<a name="dry-run"></a>
## Checking drift with `--dry`

v0.4.0 and newer. On the host:

```bash
sudo anchor -config /etc/anchor/anchor.toml --dry
echo $?   # 0 in sync, 2 would change, 1 error
```

Runs `ansible-playbook --check --diff` against this host's desired state (the
new sha if the canary admits the host, else the last applied sha), prints the
diff on stdout (logs go to stderr) and changes nothing: no host changes, no
`state.json`, no DynamoDB record. Typical uses:

- **Investigating drift:** see what the next reconcile will revert before it does.
- **Previewing a new sha:** `--dry` checks `current` only on a host the canary
  admits, and the daemon applies that sha at its next tick. To preview without
  racing it, `systemctl stop anchor` before flipping `current`, run `--dry`,
  then start the daemon again.

Cannot be combined with `--daemon`. Ansible's check-mode limits apply:
`command`/`shell` tasks are skipped, and tasks depending on an earlier change may
fail. See [Dry run](architecture.md#dry-run).

---

<a name="provisioning-secrets"></a>
## Provisioning secrets

One SM secret per node, name mirrors node identity. See [secrets.md](secrets.md)
for the full contract.

```bash
aws secretsmanager create-secret \
  --name anchor/home/production/web_server \
  --secret-string '{"DB_PASSWORD":"...","API_TOKEN":"..."}' \
  --region us-east-1
```

Updates (adds a new SecretVersion, picked up on next apply):

```bash
aws secretsmanager put-secret-value \
  --secret-id anchor/home/production/web_server \
  --secret-string '{"DB_PASSWORD":"new-value","API_TOKEN":"..."}' \
  --region us-east-1
```

For interactive changes prefer the AWS console — it validates JSON before saving.

---

<a name="members"></a>
<a name="forget"></a>
## Removing dead hosts: `anchor members` and `anchor forget`

A host stays a member of its node while its record is in the state table: until
`ttl_days` after its last write (default 15). A box destroyed without warning, such
as one replaced when a cluster is reprovisioned, is still listed by
[`anchor_hosts`](peers.md) and still gets copies from [`anchor_facts`](facts.md)
until then. Two commands fix that from any host of the fleet, with the binary,
config and credentials already on it (v0.6.0+):

```bash
sudo anchor members [-config PATH] [-l] [NODE]
sudo anchor forget  [-config PATH] [-node NODE] HOST [HOST...]
```

`NODE` and `-node` default to this host's own node. Neither command needs the
daemon stopped.

**List the node.** A reprovisioned box usually keeps its hostname, so the dead one
and its replacement share a name:

```
$ sudo anchor members home/production/es
HOSTNAME  ID       IP         FIRST RUN         LAST RUN          STATUS   VERSION
es-01     8be0d47  10.0.1.11  2026-11-02 14:02  2026-12-14 09:00  success  0.5.0
es-01     3f9a2c1  10.0.1.17  2026-12-28 09:40  2026-12-29 10:41  success  0.6.0
es-02     c41d9e0  10.0.1.18  2026-12-28 09:41  2026-12-29 10:40  success  0.6.0
```

- `ID` is the short id: 7 characters, more when two hosts of the listing share
  them; `-l` shows full ids. See [identity.md](identity.md#naming).
- Anchor does not judge which hosts are alive. An old `LAST RUN` is the hint; here
  the first `es-01` last ran two weeks ago.
- A record whose id is not the hash of its public key is not listed. It gets a
  warning on stderr with its full id, which `forget` accepts.

**Forget the dead ones**, by hostname or id:

```
$ sudo anchor forget -node home/production/es 8be0d47
forgot es-01 8be0d47: state record, 2 facts saved, 3 copies held
```

For each host, `forget` deletes its state record (peers stop listing it on their
next run, and savers stop writing it copies), the copies of values it saved for
other hosts, and every copy held for it. The facts table has no TTL, so without
`forget` those copies would stay forever.

- **A HOST that matches several hosts is an error**, listing them with their short
  ids, and nothing is deleted, for any HOST of the call. Pass the id.
- **A hostname or short id is looked up in `-node`; a full id anywhere in the
  fleet.** A full id whose record has already expired still has its facts cleaned.
- **No match is reported, not an error**, so re-running is safe.
- **No prompt and no liveness check.** A host forgotten by mistake that is still
  running writes its record on its next run and rejoins its node, with the same id
  and a new first run.
- Exit `0` when done, `1` on a usage, config or AWS error, or an ambiguous HOST.
  After an AWS error, the hosts already printed are done; re-run the command.

The permission is `dynamodb:DeleteItem` on the state table (see
[Permissions](#aws-setup)); the rest is already granted to every host.

---

<a name="fleet-visibility"></a>
## Fleet visibility

`anchor members` (above) lists one node. For the whole fleet, query DynamoDB:

```bash
# Full fleet snapshot
aws dynamodb scan \
  --table-name fleet-state \
  --region us-east-1 \
  | jq '.Items[] | {hostname: .hostname.S, id: .id.S[0:7], sha: .sha.S, status: .status.S, apply_time: .apply_time.S}'

# Single machine, by hostname (several results: hosts that share the name)
aws dynamodb scan \
  --table-name fleet-state \
  --region us-east-1 \
  --filter-expression "hostname = :h" \
  --expression-attribute-values '{":h": {"S": "web-01.example.com"}}'

# Failed machines
aws dynamodb scan \
  --table-name fleet-state \
  --region us-east-1 \
  --filter-expression "#s = :failed" \
  --expression-attribute-names '{"#s": "status"}' \
  --expression-attribute-values '{":failed": {"S": "failed"}}' \
  | jq '.Items[].hostname.S'

# Drifted machines (last reconcile had to change something)
aws dynamodb scan \
  --table-name fleet-state \
  --region us-east-1 \
  --filter-expression "#t = :r AND changed_count > :z" \
  --expression-attribute-names '{"#t": "trigger"}' \
  --expression-attribute-values '{":r": {"S": "reconcile"}, ":z": {"N": "0"}}' \
  | jq '.Items[] | {hostname: .hostname.S, changed: .changed_count.N}'
```

The table keeps only the latest tick per host. For drift history, search the
journal: `journalctl -u anchor | grep 'drift corrected'`.

DynamoDB record schema:

| Attribute | Type | Description |
|---|---|---|
| `id` (PK) | String | SHA-256 of the host's public key, hex (v0.6.0+, see [identity.md](identity.md)) |
| `hostname` | String | Fully-qualified hostname; several records may share one |
| `first_run_time` | String | ISO-8601, the record's first write; never changed (v0.6.0+) |
| `node` | String | Node path (`home/production/web_server`) |
| `sha` | String | SHA that was applied |
| `status` | String | `success` / `failed` / `skipped` |
| `apply_time` | String | ISO-8601 timestamp |
| `duration_s` | Number | Playbook runtime in seconds |
| `trigger` | String | `sha_change` / `reconcile` (absent on `skipped`) |
| `changed_count` | Number | `changed=N` from the Ansible recap (absent on `skipped`, or when no recap was printed) |
| `daemon_version` | String | Anchor binary version |
| `error` | String | Error message (empty on success) |
| `networking` | Map | IPv4 per interface, see [peers.md](peers.md) (v0.4.0+) |
| `public_key` | String | The host key's public half, base64, see [facts.md](facts.md) (v0.5.0+) |
| `ttl` | Number | Unix timestamp for auto-purge |

---

<a name="troubleshooting"></a>
## Troubleshooting

**Daemon applied nothing after SHA flip**

1. Check `current` contains the expected SHA:
   `aws s3 cp s3://my-fleet-config/current -`
2. Check `canary/<node>.txt` — an empty file blocks all machines.
3. Check daemon logs: `journalctl -u anchor -f`
4. Verify the node path in `anchor.toml` matches `nodes/<location>/<env>/<name>.yml`
   exactly (case-sensitive, underscore not dash, `.yml` extension).

**DynamoDB record shows `failed`**

Check the `error` attribute for the Ansible error message. Common causes:
- Missing package dependency in the role.
- Ansible version mismatch (role uses a module not available on the managed node).
- Credential error (check IAM permissions and credential chain).

**AWS lookups in roles fail: `Unable to locate credentials`**

Up to v0.3.2, the keys or profile in `anchor.toml` are used by the daemon only and
never reach Ansible, so `aws_secret` fails unless the host has credentials some other
way (instance profile, `/root/.aws`). Fixed in v0.4.0: upgrade.

`requires a region and none was found` has the same cause and fix. On older versions,
pass `region=` in the lookup.

**`ansible-playbook` not found**

Anchor finds `ansible-playbook` via `$PATH`. On NixOS, the standard binary path
(`/run/current-system/sw/bin`) may not be in the daemon's `$PATH`. Fix with a
systemd drop-in, `/etc/systemd/system/anchor.service.d/path.conf`:

```ini
[Service]
Environment=PATH=/run/current-system/sw/bin:/usr/local/bin:/usr/bin:/bin
```

**Every apply fails: `Read-only file system: b'/root/.ansible'`**

DynamoDB/logs show `ansible-playbook: exit status 5`; the journal shows
`Unable to create local directories(/root/.ansible/tmp): [Errno 30] Read-only
file system`. The host has the sandboxed unit written by `install.sh
--setup-systemd` before v0.3.1. Run `install.sh --upgrade --setup-systemd`
(see [Upgrading](#installation)), or check for a hand-written unit or
drop-in that sets `ProtectSystem`/`ProtectHome`.

**Daemon applies the same SHA on every poll**

Expected with reconcile on: `trigger=reconcile` runs re-apply the last applied
tree every tick. Set `[daemon].reconcile = false` to apply only on sha change.

If the record shows `trigger=sha_change` with `status=failed` every tick, the
new sha keeps failing and is retried; it is never promoted to `current/`. Fix
the tree or flip `current` back. The last applied sha is read from
`working_dir/current/.anchor_sha`; confirm the daemon can write `working_dir`.

**Every reconcile reports `changed_count > 0` on an untouched host**

A role is not idempotent, typically a `command`/`shell` task without
`changed_when`, or a template that renders differently each run. Run `--dry` to
see which task reports a change, and fix the role.

**Daemon does not start: `host key /etc/anchor/host.key: ...`**

The key file is unreadable or not a key. The daemon never overwrites it. Delete it
and start the daemon: the host gets a new key (see [The host key](facts.md#host-key)).

**`anchor_facts` lookup fails: `no copy of <name> from <host> for <this host> yet`**

Expected on a reader's first run, right after it joins the readers' node, or after
its key changed (a new key is a new id): the saving host writes the copy on its next
run. If it persists, check that the saving host's `readers` include this host's node.

**`anchor_facts` lookup fails: `host=<name> matches 2 members of <node>`**

Several hosts of the node share the hostname. Pass an id instead, usually `.id` from
`anchor_hosts` (see [identity.md](identity.md#roles)).

**`anchor forget` fails: `<HOST> matches 2 members of <node>`**

Several hosts of the node share the hostname. Run `anchor members <node>` and pass
the short id of the one to forget.

**`anchor forget` fails: `AccessDeniedException ... DeleteItem`**

The hosts' policy lacks `dynamodb:DeleteItem` on the state table (added in v0.6.0,
see [Permissions](#aws-setup)).

**`systemctl stop anchor` takes minutes**

A run was in progress; the daemon lets it finish and records it before exiting
(up to `TimeoutStopSec=30min`). See [Shutdown](architecture.md#shutdown).
`journalctl -u anchor -f` shows the run completing, then `anchor stopping`.
