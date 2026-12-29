# 12 — Host Key and Fact Hand-off

## Purpose

Some clustered applications need a value that is born on one host and used by
others: a Ceph admin host's SSH public key, the `kubeadm join` details of the
first control-plane host, the `cluster_id` the first Kafka broker generated. Often
the value is secret.

Anchor provides this by giving every host a key pair and publishing the public
key in its fleet record. A host that saves a value encrypts one copy for each
host allowed to read it; each reader decrypts its own copy with its private key.

The work is split in two, like networking (`10_networking.md`):

| Side | Where | What |
|---|---|---|
| **Daemon** | this repo | create the host key, publish the public key, pass two extra-vars |
| **Save and read** | the Ansible collection | the `anchor_facts` module and lookup, the encryption, the facts table |

This spec defines the daemon side and the **contract** the collection relies on.
The collection ([ansible-collection-anchor](https://github.com/waldman/ansible-collection-anchor))
has its own spec, including the facts table's layout.

## Host Key

### When it is created

**On daemon start, if the key file is missing.** Every host has one; there is
no setting to turn this off, so every host in the fleet can read values saved
for it.

On every start the daemon logs one line at `info` with the key path, its
id (below), the facts table name (below) and whether the key was just
created.

- **Present and valid:** used as-is. The daemon never replaces it.
- **Present but unreadable or invalid:** fatal startup error. The daemon does not
  silently create a new one: that would change the host's identity without
  anyone noticing.
- **`--dry`** never creates the key. Without one, it runs without the
  `anchor_host_key` extra-var.

The key is created by the daemon, not by `install.sh`:

- **Existing hosts** get a key the first time a daemon with this feature starts,
  without reinstalling.
- **A lost key makes a new host:** the next start creates a new key, so the
  host gets a new id (`13_host_identity.md`) and joins as a new member. The hosts
  saving values for it write copies for the new id on their next run. The old
  record stays until its TTL passes or someone deletes it.
- **Images:** an image captured before the daemon first starts carries no key, so
  every machine built from it creates its own. An image captured after the daemon
  ran carries one, and every machine built from it would share it, and so share
  one id and one record. Delete the key file before capturing an image.

### File

| Property | Value |
|---|---|
| Path | `/etc/anchor/host.key`, fixed |
| Mode | `0600`, owned by the user the daemon runs as |
| Content | X25519 private key, PKCS#8, PEM (`-----BEGIN PRIVATE KEY-----`) |

The key is the host's identity, so it lives next to `anchor.toml`, like an SSH
host key or a Puppet agent's private key, and not in `working_dir`, which holds
downloaded trees and is safe to delete. The daemon creates `/etc/anchor` if it
is missing.

The daemon never rotates the key. Rotating = deleting the file and restarting
the daemon.

### Id

The SHA-256 of the 32-byte raw public key, in hex, is the host's id: the key of
its state record (`13_host_identity.md`). It replaces the 16-character
fingerprint this spec first defined, in logs and in the collection.

## Published Field

Every state record carries the host's public key (spec 06):

| Attribute | Type | Value |
|---|---|---|
| `public_key` | String | the 32-byte raw X25519 public key, standard base64 with padding |

Written on every record (success, failed, skipped), like `networking`. Absent
only from records of daemons without this feature. `state.json` carries the same
field.

A host is first published at the end of its first run, so on that run nobody has
saved a copy for it yet. Roles that read a value fail on that run and succeed on
a later one (see the collection spec).

## Extra-Vars

| Var | Present when | Value |
|---|---|---|
| `anchor_host_key` | the key file exists (every run but a `--dry` on a host without one) | `/etc/anchor/host.key` |
| `anchor_facts_table` | always | `[state].dynamodb_table` + `-facts` |

## Facts Table Name

The facts table's name is derived from the state table's: `fleet-state` gives
`fleet-state-facts`. There is no setting for it. Every host that writes to the
same state table therefore agrees on the facts table, with nothing to configure
per host.

The daemon never calls the facts table; only the collection does. A fleet that
saves no values does not need to create it. A fleet that does, but has not
created it, gets an AWS error naming the table on the first save or read.

The facts table is separate from the state table because their keys differ: the
state table holds one item per host, keyed by `id`; the facts table holds
one item per value and reader.

## AWS Access

The daemon needs nothing new for this: it writes `public_key` with the same
record write (`UpdateItem` since `13_host_identity.md`).

The Ansible runs that save or read values need, on top of what they already have:

| Action | Resource | Used by |
|---|---|---|
| `dynamodb:GetItem`, `dynamodb:BatchGetItem` | the state table | readers, to fetch the saving host's public key |
| `dynamodb:Query`, `dynamodb:GetItem`, `dynamodb:PutItem`, `dynamodb:DeleteItem`, `dynamodb:BatchWriteItem` | the facts table | saving hosts and readers |

Who gets which permission is the fleet operator's decision: one identity for the
whole fleet, or one per host.

## Trust

**Encryption protects values from anyone who can only read the tables**:
backups, the console, an analytics export. A copy can only be opened by its
reader, and can only have been made by its saving host (see the collection spec).

**Write access to the state table is the boundary.** Whoever can write a record
can claim to be a member of any node, with a key of their choice, and receive
copies from then on. With one identity per host, limited by IAM to its own record
(`dynamodb:LeadingKeys` on `id`), the boundary holds per host. With one
identity shared by the fleet, every host is trusted equally.

## Compatibility

Additive. No configuration changes. Records from older daemons have no
`public_key`; such hosts are not readers until their daemon is upgraded. The
first start of an upgraded daemon creates the key. The key file is new and
nothing else reads `/etc/anchor/host.key`.

## Scale

- **Daemon:** no new calls. `public_key` adds about 50 bytes to each record.
- **Save and read:** cost grows with the number of readers of a value and only
  when something changes; reading is a few small items per run. Figures are in the
  collection spec.
