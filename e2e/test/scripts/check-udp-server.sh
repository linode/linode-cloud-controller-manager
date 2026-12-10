#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=e2e/test/scripts/lib.sh
source "$SCRIPT_DIR/lib.sh"

service=${1:-svc-test}
port=${2:-7070}
: "${NAMESPACE:?NAMESPACE must be set}"

ip=$(kubectl get svc "$service" -n "$NAMESPACE" -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
if [[ -z $ip ]]; then
  fail "Service $service has no load balancer ingress IP"
  exit 1
fi

printf 'loadbalancer ip: %s\n' "$ip"
if ! retry 30 5 udp_server_reachable "$ip" "$port"; then
  fail "Pod did not respond to UDP traffic through the NodeBalancer"
fi
