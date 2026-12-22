# Anchor — Secrets

The convention for delivering secrets to a machine managed by an anchor daemon.

The daemon does not fetch, cache, or materialize secrets. Retrieval happens
inside Ansible via the `amazon.aws.aws_secret` lookup plugin. The daemon's
contribution is a configurable prefix and two extra-vars it injects into
`ansible-playbook` — everything else is convention, enforced by docs and
code review, not by the daemon.

---

<a name="convention"></a>
## One JSON bundle per node

The AWS Secrets Manager secret name is derived from node identity:

```
<prefix>/<anchor_node>
```

For `[secrets].prefix = "anchor"` and node `home/production/web_server`:

```
anchor/home/production/web_server
```

**One secret per node.** No sub-paths, no per-role secrets, no per-key
secrets. The path mirrors the `nodes/` tree layout 1:1. Adding a per-key
segment would create combinatorial sprawl and force role code to know
secret names — precisely what this convention prevents.

The secret's *value* is a flat JSON object:

- Top-level object, no nesting.
- All values are strings.
- Keys are `UPPER_SNAKE_CASE` so they template directly into `.env`-style
  files without transformation.

Example:

```json
{
  "DB_PASSWORD": "...",
  "API_TOKEN": "...",
  "FEATURE_ENABLED": "true"
}
```

Multi-line values (PEM bundles, service-account JSON) are stored as a single
string with `\n` escaped inside the JSON; consumers write them verbatim.

If a role thinks it needs nested objects or a second secret bundle, that is
the signal to split the node — not to complicate the schema.

---

<a name="daemon-contribution"></a>
## Daemon contribution

Of the extra-vars passed to every `ansible-playbook` run, two serve secrets:

| Var | Present when | Source |
|---|---|---|
| `anchor_node` | always | `[daemon].node` from `anchor.toml` |
| `anchor_secret_prefix` | `[secrets].prefix` is set | `[secrets].prefix` from `anchor.toml` |

`anchor_node` is unconditional and useful beyond secrets (naming resources,
tagging, self-references). `anchor_secret_prefix` is opt-in — an unset
prefix means the extra-var is not injected and legacy trees see no change.

Both are Ansible extra-vars (`-e key=value`), not environment variables.
The daemon does not validate the prefix format, does not call AWS with it,
and does not verify the derived secret exists.

`anchor.toml` fragment:

```toml
[secrets]
prefix = "anchor"
```

Set it at install time with `install.sh --secret-prefix anchor` (v0.3.2+), not
by editing the file: the installer rewrites `anchor.toml` on every run. See
[Installation](operations.md#installation).

---

<a name="ansible-recipe"></a>
## Ansible recipe

Load the bundle once per apply as a role-local fact, then consume by key:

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

The `.env` file is a direct rendering of the SM bundle — every key becomes a
line. Adding a new environment variable is an SM-only operation; the
playbook does not change.

### `no_log` discipline

Every task whose input or output touches a secret value uses `no_log: true`.
Ansible's default logging emits task arguments in `-v` output and `changed=`
diffs. There is no partial-logging escape: `no_log` is mandatory on both the
fetch and every consumer task.

### Missing keys fail loud

Consumers reference keys directly (`_anchor_secrets['DB_PASSWORD']`
or iteration). A missing key raises a Jinja `KeyError` at template time and
the apply fails. Silent defaults for absent secrets hide bootstrap mistakes.

---

<a name="iam"></a>
## IAM

The daemon's IAM identity (see [AWS setup](operations.md#aws-setup)) needs `secretsmanager:GetSecretValue` on the prefix:

```
arn:aws:secretsmanager:<region>:<account>:secret:anchor/*
```

The daemon only ever asks for its own node's secret name. Granting `anchor/*`
avoids a policy change each time a new `location/env` appears in a node path;
narrow it (per environment, per node) if your hosts must not be able to read
each other's secrets.

Anchor does not create, rotate, or manage secrets. Provisioning is the
operator's responsibility.

---

<a name="provisioning-a-secret"></a>
## Provisioning a secret

One-time, per node. Anchor does not manage the SM secret's lifecycle.

```bash
aws secretsmanager create-secret \
  --name anchor/home/production/web_server \
  --secret-string '{"DB_PASSWORD":"...","API_TOKEN":"..."}' \
  --region us-east-1
```

Updates:

```bash
aws secretsmanager put-secret-value \
  --secret-id anchor/home/production/web_server \
  --secret-string '{"DB_PASSWORD":"new-value",...}' \
  --region us-east-1
```

Prefer editing via the AWS console for interactive changes — it validates
JSON syntax before saving. Every anchor apply fetches the current value; a
new secret revision is visible on the next apply.

---

<a name="prerequisites"></a>
## Prerequisites on the target

The `amazon.aws` Ansible collection must be installed on the target, and
`boto3` must be importable by the Ansible Python interpreter. `install.sh`
installs `boto3` but not `amazon.aws`; see
[Installation](operations.md#installation). Listing `amazon.aws` in the tree's
`requirements.yml` does not install it on hosts: Anchor does not read that file.

Ansible runs with the daemon's AWS credentials and region. Up to v0.3.2 the keys in
`anchor.toml` did not reach it; see [Troubleshooting](operations.md#troubleshooting).

---

<a name="rotation"></a>
## Rotation

Every apply fetches the current secret value from SM. Rotation is:

1. Edit the SM secret (console or `put-secret-value`).
2. Next anchor apply on that node picks it up automatically.

No cache, no invalidation, no daemon signal. This is the entire rotation
story — no separate rotation subsystem.

Rate limits: SM `GetSecretValue` is cheap ($0.05 / 10 000 calls) and each
apply fires exactly one call per role that loads the bundle. At 5-minute
polls that's ~288 calls/day/node — well under any limit.

---

<a name="escape-hatch"></a>
## Escape hatch (discouraged)

A role that legitimately needs a different secret bundle — a secret shared
across nodes, a third-party integration credential owned outside the anchor
namespace — sets its own name via a role default:

```yaml
# roles/<role>/defaults/main.yml
_anchor_secret_bundle_name: "{{ [anchor_secret_prefix, anchor_node] | join('/') }}"
```

Node file can override:

```yaml
# nodes/<location>/<env>/<node>.yml
vars:
  _anchor_secret_bundle_name: "anchor/shared/payments_api"
```

Role uses the variable in place of the inline derivation. Reserve for cases
that cannot be modelled as "the node owns its own secrets."

---

## Related

- **[facts.md](facts.md)** — values a host creates and hands to other hosts (a key, a
  cluster id). Secrets are values the operator chooses; facts are values a host makes.
- **[`waldman/anchor` spec 08_secrets.md](https://github.com/waldman/anchor/blob/master/specs/08_secrets.md)** — canonical spec.
- **[AWS setup](operations.md#aws-setup)** — the daemon's permissions.
- **[Architecture §taxonomy](architecture.md#taxonomy)** — why the node identity drives the secret name.
