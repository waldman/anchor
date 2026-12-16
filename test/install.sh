#!/usr/bin/env bash
#
# install.sh — run the installer on a clean container and check the result
#
# Usage: docker run --rm -v "$PWD:/src:ro" ubuntu:24.04 bash /src/test/install.sh
#
set -euo pipefail

fail() { echo "FAIL: $*" >&2; exit 1; }

if ! command -v curl >/dev/null; then apt-get update -qq && apt-get install -y -qq curl; fi
command -v ansible-playbook >/dev/null && fail "the image already has Ansible, nothing to prove"

# Piped, like the documented one-liner: nothing in it may read the script's stdin.
run_installer() {
  cat /src/install.sh | bash -s -- --bucket b --node home/test/node --region us-east-1 --version 0.3.2
}

# Without credentials the plugin gets as far as AWS only if it and boto3 load.
check() {
  [[ -x /usr/local/bin/anchor && -f /etc/anchor/anchor.toml ]] || fail "anchor or its config is missing"
  ansible-playbook --version | head -n 1
  out=$(AWS_EC2_METADATA_DISABLED=true ansible localhost -m debug \
    -a "msg={{ lookup('waldman.anchor.anchor_hosts', 'home/test/node') }}" \
    -e anchor_state_table=fleet-state -e anchor_aws_region=us-east-1 2>&1 || true)
  grep -q "Unable to locate credentials" <<<"$out" || fail "anchor_hosts did not load: $out"
}

run_installer
check
before=$(command -v ansible-playbook; ansible-playbook --version)
run_installer
check
[[ "$before" == "$(command -v ansible-playbook; ansible-playbook --version)" ]] || fail "second run changed Ansible"
echo "PASS"
