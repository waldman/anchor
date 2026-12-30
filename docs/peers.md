# Anchor — Finding the Other Hosts of a Node

How a role finds the other machines of its cluster (ZooKeeper, Kafka, HBase,
Hadoop, Ceph) and their IPs, without a hand-written list.

**Needs Anchor v0.4.0 or newer.** v0.3.2 and older do not publish IPs or pass
the table name to Ansible. `id` and `first_run_time` need Anchor v0.6.0 and the
collection v0.3.0 ([identity.md](identity.md)).

---

<a name="how-it-works"></a>
## How it works

1. After every run, each host writes its IPs into its record in the DynamoDB
   table, next to its node path.
2. A role asks for a node with the `anchor_hosts` lookup and gets back every host
   whose record has that node path.

All members of a cluster therefore use **the same node**: three ZooKeeper machines
all run `home/production/zookeeper`.

```yaml
zookeeper_members: "{{ lookup('waldman.anchor.anchor_hosts', 'home/production/zookeeper') }}"
```

Use `anchor_node` in place of the path to get the hosts of the node being applied.
The result is always a list, **oldest host first** (by `first_run_time`, then
`id`), and empty if the node has no hosts:

```yaml
- hostname: zk-01.example.com
  id: 3f9a2c1e5b7d40a8…               # the hash of the host's public key
  first_run_time: 2026-12-20T14:02:11Z
  node: home/production/zookeeper
  networking:
    ip:      {default: 10.0.1.15,   eth0: 10.0.1.15,   eth1: 192.168.50.15}
    prefix:  {default: 24,          eth0: 24,          eth1: 24}
    network: {default: 10.0.1.0/24, eth0: 10.0.1.0/24, eth1: 192.168.50.0/24}
```

`default` is the interface that holds the machine's default route. Use it unless
the cluster has its own network. It spares the role from knowing that one machine
calls its interface `eth0` and another `enp1s0`.

Hosts are told apart by `id`: several may share a hostname, and each is its own
entry ([identity.md](identity.md)).

---

<a name="recipes"></a>
## Recipes

**Connection string for a client**, such as Kafka's `zookeeper.connect`:

```yaml
kafka_zookeeper_connect: >-
  {{ lookup('waldman.anchor.anchor_hosts', 'home/production/zookeeper')
     | map(attribute='networking.ip.default')
     | map('regex_replace', '$', ':2181')
     | join(',') }}
# 10.0.1.15:2181,10.0.1.16:2181,10.0.1.17:2181
```

**Server list on the members themselves**, a template for `zoo.cfg`:

```jinja
{% for h in zookeeper_members %}
server.{{ h.hostname | regex_search('[0-9]+') | int }}={{ h.networking.ip.default }}:2888:3888
{% endfor %}
```

The server number comes from the hostname (`zk-01` is 1). **Never use the position
in the list as an id:** positions shift when a host joins or leaves.

**Another network, or an IP with its prefix:**

```jinja
{{ h.networking.ip.eth1 }}
{{ h.networking.ip.default }}/{{ h.networking.prefix.default }}
```

**Everyone except this host:**

```yaml
zookeeper_others: "{{ zookeeper_members | rejectattr('id', 'equalto', anchor_id) | list }}"
```

**One host for a job only one should do** (create a cluster id, bootstrap a
database): the node's oldest member. It stays first whoever joins later:

```yaml
first: "{{ zookeeper_members | first }}"
# ...
when: first.id == anchor_id
```

Compare ids, not hostnames: hosts that share a name would all match
(`anchor_id` is this host's id, passed by Anchor).

---

<a name="first-run"></a>
## A new cluster takes two runs

A host writes its record **after** its run. On its first run it is not in the list
yet, not even in its own. The other members see it on their next run.

So a new cluster sees an empty or partial list at first. State the expected size in
the node file and hold back until everyone is there:

```yaml
- name: Configure ZooKeeper
  ansible.builtin.template:
    src: zoo.cfg.j2
    dest: /etc/zookeeper/zoo.cfg
  when: zookeeper_members | length >= zookeeper_size
```

The next poll picks it up without anyone stepping in. This relies on
[reconcile](architecture.md#reconcile), which is on by default.

---

<a name="leaving"></a>
## When a host leaves the list

**A host is in the list as long as its record is in the table.** Nothing checks
whether the machine is alive, and a host whose last run failed is listed too.

A record leaves in one of two ways:

- **By itself**, `ttl_days` after the host's last write (default 15). DynamoDB may
  take a few more days to delete it.
- **By hand**, when a machine is retired. Stop its daemon first, or it writes the
  record again. Records are keyed by id; find it by hostname, then delete:

```bash
aws dynamodb query \
  --table-name fleet-state --index-name node-index --region us-east-1 \
  --key-condition-expression '#n = :n' --filter-expression 'hostname = :h' \
  --expression-attribute-names '{"#n": "node"}' \
  --expression-attribute-values '{":n": {"S": "home/production/zookeeper"}, ":h": {"S": "zk-03.example.com"}}' \
  | jq -r '.Items[] | "\(.id.S) \(.first_run_time.S) \(.networking.M.ip.M.default.S)"'

aws dynamodb delete-item \
  --table-name fleet-state \
  --region us-east-1 \
  --key '{"id": {"S": "<id>"}}'
```

  Several lines mean several hosts share the name; `first_run_time` and the IP tell
  which is which.

Keep `reconcile = true` on cluster members. With it off, a host writes only when
the sha changes, and a healthy host can expire from the table.

---

<a name="requirements"></a>
## What it needs

| What | Where it comes from |
|---|---|
| The `waldman.anchor` collection and `boto3` on each host | `install.sh`, see [Installation](operations.md#installation) |
| The `node-index` index on the table | see [AWS setup](operations.md#aws-setup) |
| `dynamodb:Query` on that index | see [AWS setup](operations.md#aws-setup) |
| Table name, region and AWS credentials | Anchor passes them to Ansible from `anchor.toml` |

If the table cannot be read, the lookup fails the task. It never returns an empty
list because of an error.

---

<a name="limits"></a>
## Limits

- IPv4 only, and only the first address of each interface.
- No gateway and no DNS servers.
- It answers "who is in this cluster". To carry other values between hosts, such
  as a Kafka `cluster_id` or a Ceph key, see [facts.md](facts.md).

---

## Related

- **[Architecture: cluster members](architecture.md#cluster-members)**: why it works this way.
- **[Anchor spec 10](https://github.com/waldman/anchor/blob/master/specs/10_networking.md)**: what each host publishes.
- **[`ansible-collection-anchor`](https://github.com/waldman/ansible-collection-anchor)**: the plugin.
