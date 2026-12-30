# Anchor — Handing Values Between Hosts

How one host hands a value it created to other hosts: the Ceph admin host's SSH
public key, the `kubeadm join` details of the first control-plane host, the
`cluster_id` of the first Kafka broker. Values are often secret, so every copy is
encrypted for the one host that reads it.

**Needs Anchor v0.6.0 or newer** (host keys and [ids](identity.md)) **and the
`waldman.anchor` collection v0.3.0 or newer** (the plugins). With Anchor v0.5.0,
use collection v0.2.0; the upgrade is in [identity.md](identity.md#upgrading).

---

<a name="how-it-works"></a>
## How it works

1. **Every host has a key pair.** The daemon creates `/etc/anchor/host.key` on its
   first start and publishes the public key in the host's state record
   (`public_key`). Nothing to configure.
2. **The host that has the value saves it** with the `waldman.anchor.anchor_facts`
   module. It writes one copy per reader host, each encrypted with that reader's
   public key, to the facts table.
3. **A reader reads it** with the `waldman.anchor.anchor_facts` lookup, which finds
   its own copy and decrypts it with its private key.

Save, on the host that has the value:

```yaml
- waldman.anchor.anchor_facts:
    name: ceph_admin_pubkey
    value: "{{ pubkey.content | b64decode }}"
    readers:
      - home/production/ceph-mon
      - home/production/ceph-osd
```

Read, on any reader:

```yaml
# one entry per saving host, oldest first
keys: "{{ lookup('waldman.anchor.anchor_facts', 'home/production/ceph-mon', 'ceph_admin_pubkey') }}"
# → [{"host": "mon-1.example.com", "id": "3f9a2c1e…", "value": "ssh-ed25519 AAAA..."}]

# the value saved by one host: a hostname or an id
key: "{{ lookup('waldman.anchor.anchor_facts', 'home/production/ceph-mon', 'ceph_admin_pubkey',
                host='mon-1.example.com') }}"
```

- **`readers` is a list of node paths**, resolved to hosts on every run, the way
  [`anchor_hosts`](peers.md) resolves them. Default: the saving host's own node. The
  saving host always keeps a copy for itself.
- **A value belongs to the host that saved it**, by its id. Several hosts may save a
  value under the same name, also hosts that share a hostname; nobody overwrites
  anyone else's. The lookup returns them all, or the one asked for with `host=`.
- **`host=` takes a hostname or an id** ([identity.md](identity.md#naming)). If
  several members of the node share the hostname, the lookup fails and lists them
  with their short ids; pass an id from `anchor_hosts` instead.
- **An unchanged run writes nothing** and reports `changed: false`. Under `--dry`
  the module reports the change and writes nothing.
- **Values are secret:** the module never logs them; tasks that use them set
  `no_log: true`.

---

<a name="recipes"></a>
## Recipes

**One value for a whole cluster, created by one host.** Let the node's oldest
member create it: `first` of [`anchor_hosts`](peers.md), compared by id. It formats
its storage and shares the id it has on disk; the others read it before they format:

```yaml
- ansible.builtin.set_fact:
    first: "{{ lookup('waldman.anchor.anchor_hosts', anchor_node) | first }}"

- waldman.anchor.anchor_facts:
    name: cluster_id
    value: "{{ kafka_meta['cluster.id'] }}"
  when: first.id == anchor_id

- ansible.builtin.set_fact:
    kafka_cluster_id: "{{ lookup('waldman.anchor.anchor_facts', anchor_node, 'cluster_id',
                                 host=first.id) }}"
  when: first.id != anchor_id and not kafka_formatted
  no_log: true
```

Nobody types an id: it comes out of one lookup and goes into the next. When the
first host leaves, the next oldest becomes first and shares the same id from its
own disk.

**A key from one node to another.** The Ceph monitors hand their admin public key to
the OSD hosts, which add it to `authorized_keys`:

```yaml
# on ceph-mon
- waldman.anchor.anchor_facts:
    name: ceph_admin_pubkey
    value: "{{ pubkey.content | b64decode }}"
    readers: [home/production/ceph-osd]

# on ceph-osd
- ansible.posix.authorized_key:
    user: root
    key: "{{ item.value }}"
  loop: "{{ lookup('waldman.anchor.anchor_facts', 'home/production/ceph-mon', 'ceph_admin_pubkey') }}"
  no_log: true
```

**A value no host has yet** (a password the operator chooses) is not a hand-off. It
goes in the node file or the [node's secret](secrets.md).

---

<a name="timing"></a>
## A value arrives a run later

A host publishes its public key at the end of its **first** run, so on that run
nobody has made a copy for it yet: a lookup with `host=` fails with a message that
says which host it waits for:

```
no copy of cluster_id from kafka-1 (3f9a2c1) for kafka-2 (c41d9e0) yet; it is written on kafka-1's next run
```

The copy is written on the saving host's next run, and the reader succeeds on its
run after that: about two poll intervals. Roles that need a value only once
(formatting, joining) read it only then, and the next poll picks it up without
anyone stepping in. This relies on [reconcile](architecture.md#reconcile), which is
on by default.

Without `host=`, the lookup returns what is there, possibly an empty list.

---

<a name="changes"></a>
## When readers change

On every run the saving host keeps exactly one copy per reader:

| What happened | On the saving host's next run |
|---|---|
| A host joined a reader node | it gets its copy |
| A reader's key changed (rebuilt host, key file deleted) | it is a new host, with a new id: it gets its copy. The old id keeps its copy until its record leaves the table |
| A host left (its record expired or was deleted, or it moved node) | its copy is deleted |
| A reader was renamed | only the saving host's own copy is rewritten |

A host that left may still remember a value it already read. Change the value if
that matters.

The lookup accepts a copy only if its saving host is **in the table and in the node
asked for**. Copies from a host that left are ignored. A host whose key changed is a
new host: as a reader it has no copies until the saving host's next run; as a saver
its old copies count until its old record leaves the table.

---

<a name="host-key"></a>
## The host key

`/etc/anchor/host.key`: an X25519 private key, PEM, mode `0600`, owned by root. The
daemon creates it on first start and never replaces it. The host's
[id](identity.md) is the hash of its public key; on start the daemon logs it:

```json
{"level":"INFO","msg":"host key","path":"/etc/anchor/host.key","id":"3f9a2c1e5b7d40a8…","created":false,"facts_table":"fleet-state-facts"}
```

- **Do not copy it between hosts, or bake it into an image.** Hosts that share a key
  share one id: they overwrite each other's record and can open each other's
  copies. Delete it before taking an image; each machine then creates its own on
  first start.
- **Losing it makes a new host.** Delete it and restart the daemon: the host gets a
  new key and a new id, joins its node as a new member after its next run, and the
  saving hosts write it copies on theirs. Its old record lists it twice until the
  record's TTL passes.
- **An unreadable or invalid key stops the daemon** at start, with
  `host key /etc/anchor/host.key: ...` in the journal. It is never overwritten.
  Delete the file to get a new key.
- **`--dry` never creates it.** Without a key, `--dry` runs without `anchor_host_key`.

---

<a name="security"></a>
## What it protects

- **Only the reader can open its copy.** Each copy is encrypted with a key that only
  the saving host and that reader can compute (X25519, HKDF-SHA256,
  ChaCha20-Poly1305: the construction of NaCl's `crypto_box`). Read access to the
  facts table reveals names, ids and hostnames, never values.
- **Only the saving host can have made it.** A host that can write the facts table
  cannot forge a copy from another host, or move one to another value, node or
  reader: it fails to decrypt.
- **The state table is the trust boundary.** Readers take the saving host's public
  key from its state record, and only from a record whose id is the hash of that
  key: a record cannot claim another host's id. Whoever can write the state table
  can still join any node under a key of their own, or delete records. The daemon's credentials can; how they are given out (one IAM user
  for the fleet, one per host) is your decision, see
  [Permissions](operations.md#aws-setup).

---

<a name="requirements"></a>
## What it needs

| What | Where it comes from |
|---|---|
| The host key, and `id` and `public_key` in each record | the daemon (v0.6.0+) |
| The facts table, named `<state table>-facts` | the operator, see [Facts table](operations.md#facts-table) |
| Permissions on both tables | see [Permissions](operations.md#permissions) |
| The `waldman.anchor` collection and `boto3` on each host | `install.sh`, see [Installation](operations.md#installation) |
| `anchor_facts_table`, `anchor_host_key`, `anchor_id`, `anchor_state_table`, `anchor_aws_region`, AWS credentials | Anchor passes them to Ansible |

The facts table's name is not configured: Anchor passes the state table's name plus
`-facts` (`fleet-state` gives `fleet-state-facts`), so every host that shares a state
table uses the same facts table.

Every error fails the task, with a message naming the value, the saving host and the
reader. None is turned into an empty result.

---

<a name="limits"></a>
## Limits

- A value is a string of up to 256 KB.
- Deleting a value: delete its items from the facts table by hand.
- No history of old values.
- Values for the whole fleet do not belong here: use the node file or the node's
  secret.

---

## Related

- **[Architecture: fact hand-off](architecture.md#fact-hand-off)**: why it works this way.
- **[Anchor spec 12](https://github.com/waldman/anchor/blob/master/specs/12_host_key.md)**: the host key and what the daemon passes.
- **[identity.md](identity.md)**: host ids, and naming hosts by hostname or id.
- **[Collection spec 02](https://github.com/waldman/ansible-collection-anchor/blob/master/specs/02_anchor_facts.md)**: the module, the lookup, the table layout and the encryption.
- **[peers.md](peers.md)**: finding the other hosts of a node.
