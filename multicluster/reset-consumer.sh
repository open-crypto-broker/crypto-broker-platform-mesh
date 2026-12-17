#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"

echo "Resetting PostgreSQL only; the cluster, ServiceAccount, token and database PVC are preserved."
kubectl --context crypto-broker-cluster -n default \
  delete secret crypto-broker-injection --ignore-not-found
kubectl --context consumer-cluster -n default \
  delete deployment postgres --ignore-not-found --cascade=foreground --wait=true --timeout=120s
kubectl --context consumer-cluster -n default \
  delete configmap postgres-crypto-broker-profiles --ignore-not-found
kubectl --context consumer-cluster apply -f consumer.yaml
kubectl --context consumer-cluster -n default \
  rollout status deployment/postgres --timeout=180s

echo "PostgreSQL is ready without Crypto Broker. consumer.kubeconfig is unchanged; valid tokens remain usable until expiry."
