# 13 — Host Identity

## Purpose

A host is identified by its key, not its name.

Until now the state table was keyed by `hostname`. Two machines with the same
name overwrote each other's record, and only one of them was ever a member. That
is common: an auto-scaled group of cloud instances often gives the whole group
one hostname. A reprovisioned machine that kept its name also could not be told
apart from the machine it replaced.

Every host already has a key pair (`12_host_key.md`). Its **id** is derived from
the public key, so it is unique across the fleet without anyone allocating it,
and it stays the same for as long as the key does.

**People keep typing hostnames.** An id is a key that the system passes around,
never something a person has to look up for normal work. Everywhere a host is
named (canary lists, `anchor forget`, the collection's `host=`), a hostname is
accepted. An id is needed only to pick one host out of several with the same
name, and then a short prefix is enough, as with git commits.

## Id

| Property | Value |
|---|---|
| Full id | SHA-256 of the 32-byte raw X25519 public key, 64 lowercase hex characters |
| Short id | the shortest prefix of at least 7 characters that no other host of the same node shares |

- **The id follows the key.** Deleting `host.key` or reprovisioning the machine
  gives the host a new id: to the fleet it is a new host. Its old record stays
  until its TTL passes or someone deletes it.
- **A key copied to two machines gives them one id.** They write the same record
  and overwrite each other, as two machines with one name used to. Delete the key
  file before capturing an image (`12_host_key.md`).
- The **fingerprint** of spec 12 is replaced by the id. The daemon logs the full
  id at startup where it logged the fingerprint.

### Short ids

Short ids are shown by tools that list hosts (`anchor members`) and accepted
everywhere a host is named. They follow git's rules:

- **Shown:** 7 characters, or more for the hosts of a listing whose first 7 are
  shared within that listing.
- **Accepted:** any prefix of 7 to 64 characters.
- **A prefix that matches more than one host** is an error that lists them, where
  one host is expected. It is never resolved by guessing.

A short id is unique **within a node**, not across the fleet. Seven characters
give 2^28 values: among 1,000 hosts of one node, the chance that any two share
one is about 0.2%. Across 300,000 hosts, about 170 pairs would.

A short id that is unique today can match a second host after hosts join. Where
a reference is stored for a long time, use the full id.

## Host References

Where a host is named, the name is a **reference**: a hostname or an id.

- A reference matches every host whose `hostname` equals it.
- A reference of 7 to 64 lowercase hex characters also matches every host whose
  id starts with it.

The match is a set. Each place that takes a reference says what it does with
several matches:

| Where | Several matches |
|---|---|
| Canary list (`04_canary.md`) | all of them are canaries |
| `anchor forget` | error, listing the matches with their short ids |
| the collection's `host=` | error, listing the matches with their short ids |

A full id is found with one `GetItem`, anywhere in the fleet. A hostname or a
shorter prefix is found within one node, with a `Query` on `node-index`; the
command or plugin taking it names that node.

A hostname of 7 or more hex characters (`deadbeef`) is also a prefix. It then
matches that host and any host whose id starts with it, which is reported like
any other ambiguity.

## State Record

### Key

| Property | Before | Now |
|---|---|---|
| Partition key | `hostname` | `id` (String, the full id) |
| `hostname` | the key | an attribute |

`node-index` (`10_networking.md`) keeps `node` as partition key and has `id` as
sort key, so a prefix is a `begins_with` condition on the sort key.

### New attributes

| Attribute | Type | Value |
|---|---|---|
| `id` | String | the full id |
| `first_run_time` | String | ISO8601 UTC: the `apply_time` of the record's first write. Never changed afterwards |

The record already carries what tells same-name hosts apart: `first_run_time`
(which one is new), the IP of the default route (`networking.ip.default`, which
one to look at; `10_networking.md`), and `apply_time` (which one is gone).

`first_run_time` resets when the record goes and comes back: a host that is off
for longer than `state.ttl_days`, or one that is forgotten and rejoins.

### Write

The daemon writes its record with **`UpdateItem` instead of `PutItem`**, because
`first_run_time` must survive every later write:

- `SET` every attribute of the write, and
  `first_run_time = if_not_exists(first_run_time, :apply_time)`.
- `REMOVE` the optional attributes this write does not carry (`trigger`,
  `changed_count`, `networking`), so the record is the same as `PutItem` would
  leave, plus `first_run_time`.

Still one call per tick. A failed write is still non-fatal (`06_state.md`).

`state.json` carries `id` but not `first_run_time`: the daemon does not read its
own record back.

### Records that are not what they say

A record's id is checked against its `public_key`. Readers (`anchor members`,
the collection) ignore a record whose id is not the SHA-256 of its public key.
A writer cannot claim another host's id with its own key.

Write access to the state table is still the trust boundary (`12_host_key.md`).
A writer can still overwrite another host's record, but the result is ignored
rather than believed. With one identity per host, IAM can limit each host to its
own record with `dynamodb:LeadingKeys` on `id`.

## Extra-Vars

| Var | Value |
|---|---|
| `anchor_id` | the host's full id |

Passed on every run but a `--dry` on a host without a key, like
`anchor_host_key`. A role compares `anchor_id` with an id from the collection to
know whether it runs on a given host. Comparing `inventory_hostname` would match
every host with that name.

The inventory, `inventory_hostname` and `host_vars/<hostname>/` stay by
hostname: hosts with the same name get the same variables, which is what a
group of identical instances wants.

## Collection Contract

The collection ([ansible-collection-anchor](https://github.com/waldman/ansible-collection-anchor))
changes in its own specs. What it relies on from this one:

- Records keyed by `id`, with `hostname`, `first_run_time` and `public_key`, and
  `node-index` sorted by `id`.
- `anchor_id` in every run.
- Host references as defined above, for `host=`.

The collection change is breaking: `anchor_hosts` returns `id`; the facts table
is keyed by reader id and saving host id; the `anchor_facts` lookup returns a
list. It is released as a new minor version, together with the daemon.

## AWS Access

| Who | Before | Now |
|---|---|---|
| Daemon, state table | `dynamodb:PutItem` | `dynamodb:UpdateItem` |

Nothing else changes for the daemon.

## Migration

DynamoDB cannot change a table's key, so **both tables are recreated**: the state
table with `id` as partition key and the new `node-index`, the facts table with
the collection's new keys.

1. Recreate both tables.
2. Upgrade every host's daemon and collection.

Between the two steps, older daemons fail to write their records (missing key).
That is logged and non-fatal, and their runs continue. After the upgrade:

- **Records** are back after one tick, with `first_run_time` set to that tick.
- **Facts** are back after the saving hosts' next run. Until then a `host=`
  lookup fails with "no copy yet", as on a host's first run.

There is no conversion of old records: they rebuild themselves within a tick or two.

## Compatibility

Breaking, by design. The daemon and the collection are upgraded together, after
the tables are recreated. Configuration does not change. A canary list of
hostnames means what it meant before.

## Out of Scope

- **`anchor members` and `anchor forget`**: `14_members_forget.md`. They show short ids,
  full ids with `-l`, `first_run_time` and the default IP, and take references.
- **`host_vars/` by id**: hosts with the same name share variables.
- **Renaming a host**: it changes the record's `hostname` on the next write and
  nothing else. Its id, facts and `first_run_time` stay.
