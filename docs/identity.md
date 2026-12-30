# Anchor — Host Identity

How Anchor tells hosts apart, and how people and roles name them.

**Needs Anchor v0.6.0 or newer and the `waldman.anchor` collection v0.3.0 or
newer.** Both change together; see [Upgrading](#upgrading).

---

<a name="what"></a>
## A host is its key

Every host has a key pair, created by the daemon on first start
(`/etc/anchor/host.key`, see [The host key](facts.md#host-key)). The host's **id**
is the SHA-256 of its public key, 64 hex characters:

```
3f9a2c1e5b7d40a8c6e2f1b9d3a7c5e8f0b2d4a6c8e1f3b5d7a9c0e2f4b6d8a1
```

The state table is keyed by this id, not by hostname. So:

- **Hosts with the same hostname are separate hosts.** An auto-scaled group whose
  instances all call themselves `web`, or a rebuilt machine that kept its name,
  each get their own record.
- **Nobody hands out ids.** They come from the keys, so they are unique across the
  fleet without coordination.
- **The id follows the key.** Delete `host.key`, or rebuild the machine, and it
  comes back as a new host. Its old record stays until its TTL passes, or until
  [`anchor forget`](operations.md#forget) removes it.
- **A copied key is one host.** Two machines with the same `host.key` write the
  same record and overwrite each other. Delete the key before taking an image.

The daemon logs the id on every start:

```json
{"level":"INFO","msg":"host key","path":"/etc/anchor/host.key","id":"3f9a2c1e5b7d40a8…","created":false,"facts_table":"fleet-state-facts"}
```

Each record also carries `first_run_time`, set on the record's first write and
never changed, and the host's default IP (`networking.ip.default`). Between them
they tell same-name hosts apart: which one is new, and which one to look at.

---

<a name="naming"></a>
## Naming a host: hostname or id

**People keep typing hostnames.** Wherever a host is named, a hostname works:
canary lists, the `host=` option of the [`anchor_facts`](facts.md) lookup, and
[`anchor forget`](operations.md#forget). `anchor members` shows the short ids.

An id is only needed to pick one of several hosts with the same name. Then a
**short id** is enough, as with git commits: the first 7 characters, or any
longer prefix.

| You write | It names |
|---|---|
| `web-01.example.com` | every host with that hostname |
| `3f9a2c1` (7 to 64 lowercase hex characters) | the host whose id starts with it |
| `3f9a2c` (6 characters or fewer) | a hostname, never an id |

Where one host is expected (`host=`), a name that matches several is an error
listing them with their short ids, so you can pick one. In a canary list, every
host it matches applies.

A short id is unique within a node, not across the fleet. In anything kept for a
long time, use the full id: a prefix that is unique today can match a host that
joins tomorrow.

---

<a name="roles"></a>
## In roles: pass ids, never type them

Anchor passes `anchor_id`, the host's own full id, to every run. Roles compare ids
that come out of one lookup and go into the next; nobody looks one up by hand.

**One host does something for the whole node.** [`anchor_hosts`](peers.md) lists
the node's hosts oldest first, so `first` is the node's oldest member. It stays
first until it leaves, whoever joins later:

```yaml
- ansible.builtin.set_fact:
    first: "{{ lookup('waldman.anchor.anchor_hosts', anchor_node) | first }}"

- name: only on the first host
  ...
  when: first.id == anchor_id
```

**Compare ids, never hostnames.** `inventory_hostname == first.hostname` is true on
every host of a group that shares one name.

`inventory_hostname` and `host_vars/<hostname>/` stay by hostname: hosts with the
same name get the same variables, which is what a group of identical instances
wants.

---

<a name="canary"></a>
## Canary by id

A canary line may be an id or a prefix, next to hostnames:

```
# canary/home/production/web.txt
web-01.example.com
3f9a2c1
```

The daemon checks the list against itself only, without reading the table. A
short prefix that another host's id also starts with makes that host a canary
too; for long rollouts, use full ids. See [Staged rollouts](operations.md#canary-rollouts).

---

<a name="upgrading"></a>
## Upgrading to v0.6.0

DynamoDB cannot change a table's key, so the state table is **recreated** with
`id` as its key (see [Table](operations.md#aws-setup)), and the hosts' permission
to write it changes from `PutItem` to `UpdateItem`.

1. Recreate the state table and update the permissions.
2. Upgrade every host's daemon (v0.6.0) and collection (v0.3.0) together.

Between the two steps, older daemons cannot write their records. That is logged
and is not fatal: their runs continue. After the upgrade:

- **Records** come back on each host's next run, with `first_run_time` set to
  that run.
- **Values in the facts table** are keyed by id too. Empty the facts table when
  recreating the state table; the saving hosts write new copies on their next run.
  Until then a `host=` lookup fails with `no copy ... yet`, as on a host's first
  run.

Roles change in three places:

| Before (v0.2.0) | Now (v0.3.0) |
|---|---|
| `anchor_hosts` sorted by hostname | oldest first, each entry with `id` and `first_run_time` |
| `inventory_hostname == kafka_first_host` | `first.id == anchor_id` |
| `anchor_facts` lookup returns `{hostname: value}` | a list of `{host, id, value}`; use `map(attribute='value')` |

---

## Related

- **[Anchor spec 13](https://github.com/waldman/anchor/blob/master/specs/13_host_identity.md)**: ids, short ids, host references, the record.
- **[peers.md](peers.md)**: finding the other hosts of a node.
- **[facts.md](facts.md)**: handing values between hosts.
