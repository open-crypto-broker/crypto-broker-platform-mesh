## 1. Create two local clusters

Requires Docker running, `kind` and `kubectl` installed.

- `crypto-broker-cluster`: runs the operator.
- `consumer-cluster`: runs PostgreSQL and the injected Crypto Broker.

```bash
kind create cluster --name crypto-broker-cluster
kind create cluster --name consumer-cluster

kubectl config rename-context kind-crypto-broker-cluster crypto-broker-cluster
kubectl config rename-context kind-consumer-cluster consumer-cluster
```

Check both clusters:

```bash
kind get clusters
```

Use the `default` namespace in both clusters.

## 2. Delete the clusters

This removes both clusters and their local data.

```bash
kind delete cluster --name crypto-broker-cluster
kind delete cluster --name consumer-cluster
```

## 3. Build images

Run from `multicluster/`. Build and load the broker server into the consumer cluster:

```bash
docker buildx build --load -t crypto-broker-server:multicluster \
  -f ../../crypto-broker-server/docker/Dockerfile ../../crypto-broker-server
kind load docker-image crypto-broker-server:multicluster --name consumer-cluster
```

Build and load the operator into the operator cluster:

```bash
docker build -t crypto-broker-operator:multicluster .
kind load docker-image crypto-broker-operator:multicluster --name crypto-broker-cluster
```

## 4. Deploy the consumer cluster

Run from `multicluster/`. Deploy PostgreSQL and injection permissions:

```bash
kubectl --context consumer-cluster apply -f consumer.yaml
kubectl --context consumer-cluster -n default rollout status deployment/postgres --timeout=180s
```

Get the access token (10 days requested) and internal cluster address:

```bash
kubectl --context consumer-cluster -n default create token crypto-broker-injector --duration=240h
docker inspect --format '{{(index .NetworkSettings.Networks "kind").IPAddress}}' consumer-cluster-control-plane
```

Set `user.token` and `cluster.server` (`https://<IP>:6443`) in `consumer.kubeconfig` using these values. Keep the token private; recreating the cluster invalidates it.

PostgreSQL runs alone until the operator receives an injection request.

## 5. Deploy the operator

Run from `multicluster/`:

```bash
kubectl --context crypto-broker-cluster apply -f operator.yaml
kubectl --context crypto-broker-cluster -n default rollout status deployment/crypto-broker-operator --timeout=120s
```

The operator watches the `crypto-broker-injection` Secret in the `default` namespace for injection requests.

## 6. Inject to operator

Run from `multicluster/`. Send `consumer.kubeconfig` to the operator to trigger injection into the consumer's PostgreSQL Pod:

```bash
kubectl --context crypto-broker-cluster -n default apply -f - <<EOF
apiVersion: v1
kind: Secret
metadata:
  name: crypto-broker-injection
  annotations:
    request-id: "$(uuidgen)"
type: Opaque
data:
  kubeconfig: "$(base64 < consumer.kubeconfig | tr -d '\n')"
EOF
```
