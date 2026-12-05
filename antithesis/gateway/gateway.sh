#!/bin/sh
# Start hull network-gateway with a deny-default egress policy: guests may
# reach up-allowed by name, through the gateway's DNS, and up-cidr by its
# address. Nothing else, and in particular not the trap.
set -eu
until cidr=$(getent ahostsv4 up-cidr | awk 'NR==1{print $1}') && [ -n "$cidr" ]; do sleep 0.2; done
echo "up-cidr is $cidr"
exec /usr/local/bin/hull network-gateway \
  --socket /sock/gw.sock --api /sock/gw.api \
  --egress-default deny \
  --egress-allow host=up-allowed \
  --egress-allow "cidr=$cidr/32"
