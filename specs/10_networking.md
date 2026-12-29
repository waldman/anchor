# 10 — Networking Facts and Membership

## Purpose

Clustered applications (ZooKeeper, Kafka, HBase, Hadoop, Ceph, ...) need the
addresses of every other member of the same role. Anchor provides this by having
every daemon publish its host's IPv4 networking into its fleet record, and by
making the fleet table queryable by node.

The work is split in two:

| Side | Where | What |
|---|---|---|
| **Publish** | this repo (the daemon) | collect the host's networking, write it into every state record |
| **Read** | a separate Ansible collection | a lookup plugin that returns the members of a node, for use in roles |

This spec defines the publish side and the **contract** the read side relies on:
the record fields, the index, how long a record lasts. The collection
([ansible-collection-anchor](https://github.com/waldman/ansible-collection-anchor))
has its own spec.

## Membership

**A node's members are the hosts whose record has that `node`.** Several hosts
share a node path (that is what canary lists choose between), so
`aws/production/zookeeper` already names "the ZooKeeper role in production". No
separate cluster or group concept.

A cluster that spans several node paths (an HBase master node and a
regionserver node) is read as the union of those nodes.

## Published Fields

Each record carries a `networking` attribute: three flat maps, keyed by interface
name, plus a `default` key in each.

```
networking:
  ip:      {default: 10.0.1.15,   eth0: 10.0.1.15,   eth1: 192.168.50.15}
  prefix:  {default: 24,          eth0: 24,          eth1: 24}
  network: {default: 10.0.1.0/24, eth0: 10.0.1.0/24, eth1: 192.168.50.0/24}
```

| Map | Value | Example | Use |
|---|---|---|---|
| `ip` | IPv4 address, no prefix | `192.168.50.15` | peer lists, connection strings |
| `prefix` | prefix length, a number | `24` | rebuilding `ip/prefix` (VIPs, `ip addr add`) |
| `network` | the subnet, CIDR | `192.168.50.0/24` | Ceph `public_network`, firewall allow-lists, bind ranges |

In a role: `"{{ peer.networking.ip.eth1 }}/{{ peer.networking.prefix.eth1 }}"`.

The three maps always have the same keys.

### What is collected

- **Interfaces:** every interface that is up and not a loopback.
- **Address:** the interface's first IPv4 address as reported by the kernel (its
  primary), skipping link-local (`169.254.0.0/16`). An interface with no
  remaining IPv4 address is left out.
- **`default`:** the same values as the interface that carries the IPv4 default
  route: the `0.0.0.0/0` row of `/proc/net/route`, lowest metric first. No
  default route → no `default` key.
- Every other interface is published as-is, including bridges such as `docker0`.
  There is no include/exclude configuration.

An interface literally named `default` is shadowed by the `default` key.

### Deliberately not published

- **IPv6** and **secondary IPv4 addresses.** One IPv4 address per interface keeps
  the maps flat. IPv6 can be added later as new fields (e.g. `ip6`) without
  changing these.
- **Gateway, DNS resolvers, MAC, MTU.** The record holds what *other* hosts need
  to reach or configure against this one. What a host needs about itself, Ansible
  already gathers locally every run (`ansible_default_ipv4.gateway`, ...).
  Anything else would turn the record into a general fact store.

## When It Is Collected

Fresh on **every record write** (success, failed and skipped), just before the
write. Collection reads the kernel only (interfaces and `/proc/net/route`); it
makes no network calls.

If collection fails, the daemon logs a warning and writes the record without
`networking`. A collection error never fails or skips a run.

A host with no published interface (only loopback) writes no `networking`.

## How Long a Host Is a Member

**As long as its record is in the table.** Neither side judges whether a host is
alive. A record leaves the table when its TTL passes (`state.ttl_days` after the
last write) or when someone deletes it, for example with `anchor forget`
(`14_members_forget.md`).

Keep `reconcile = true` on the members: every tick then renews the TTL. With
reconcile off, a host writes only when the sha changes, so a healthy host that
sees no change for `ttl_days` drops out of the table.

## Index

The read side queries a global secondary index on the state table:

| Property | Value |
|---|---|
| Name | `node-index` |
| Partition key | `node` (String) |
| Sort key | `id` (String, `13_host_identity.md`) |
| Projection | `ALL` |

The index belongs to the table definition (infrastructure), not to the daemon.
The daemon never creates or reads it, and writes work the same with or without
it. Hosts that only publish need no new permission. The read side needs
`dynamodb:Query` on `<table-arn>/index/node-index`.

## Scale

Membership must not cost every host a read of the fleet:

- **Writes:** unchanged in number: one record write per host per tick. The index
  adds one index write per record write, and `networking` adds a few hundred bytes
  per record.
- **Reads:** one `Query` per node a role asks about, returning only that node's
  records. Cost grows with the size of the clusters a host reads, never with
  fleet size. Hosts whose roles do not ask read nothing.

## Local State

`state.json` carries the same `networking` object, so `cat
/var/lib/anchor/state.json` shows what the host publishes.

## Compatibility

Additive. Records from older daemons have no `networking`; the read side skips
them (a host without published addresses cannot be used as a peer). Field names
in this spec only ever gain siblings; existing ones do not change meaning.

## Relation to Fact Hand-off

Hand-off (one host publishes a value, often secret, that others consume; e.g. a
Kafka `cluster_id`) is `12_host_key.md`. It uses the same membership by node
path, and its own table. Nothing in this spec writes outside the host's own
record.
