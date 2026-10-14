# kube-volume-handoff

Lets single-replica Deployments with a `ReadWriteOnce` volume use `RollingUpdate`, unsticking the rollout when the new
pod lands on a different node than the old one.

## Why

`RollingUpdate` starts the new pod before stopping the old one. An RWO volume can be mounted by any number of pods,
but only on **one node**. So a rolling update works as long as the new pod is scheduled next to the old one (a
preferred `podAffinity` to the Deployment's own pods makes that the normal case), and you get a zero-downtime rollout.

When the old node can't take the new pod (it's cordoned, full, etc.), the new pod goes elsewhere and waits forever on
`Multi-Attach error for volume`. The old pod is never stopped, because the new pod never becomes ready. The site keeps
serving, but the rollout is stuck until someone deletes the old pod.

`Recreate` avoids that, but costs a short outage on every env or image change.

kube-volume-handoff gives you both. It watches pods that are scheduled but still `Pending`, and when one from an
opted-in Deployment has been stuck for `GRACE_PERIOD` (default 15s) it scales the Deployment's old ReplicaSet to 0.
The volume detaches, attaches to the new pod's node, and the rollout finishes. During a rolling update the Deployment
controller only ever scales old ReplicaSets down, so it does not undo this.

Node drains (k8s upgrades) don't need this at all: eviction deletes the old pod first, the volume detaches, and the
replacement attaches it. kube-volume-handoff only matters for rollouts (env change, image bump, `rollout restart`) that
start while the old pod's node can't take the new one.

## When it acts

A pod is handed the volume only if **all** of these hold:

- It is scheduled to a node, still `Pending`, and older than `GRACE_PERIOD`.
- It belongs to the current ReplicaSet of a `RollingUpdate`, unpaused Deployment that matches `SELECTOR` (default
  `volume-handoff.clevyr.com/enabled=true`).
- One of its PVCs is `ReadWriteOnce` (and not `ReadWriteMany`), and is used by a running pod on a **different** node.
- Every such pod belongs to an **older** ReplicaSet of the **same** Deployment and is not already terminating.

If a volume is held by anything else (a backup Job, for example), it waits and checks again every 30s.

Opted-in Deployments are cached, so pods from other Deployments are skipped without any API calls. When an opted-in
Deployment's spec changes (it opts in, is unpaused, or starts a new revision), pending pods in its namespace are
checked again.

## Opting in

Label the Deployment itself (not its pod template, so opting in or out doesn't trigger a rollout), and add a preferred
affinity so rollouts normally stay on the same node:

```yaml
metadata:
  labels:
    volume-handoff.clevyr.com/enabled: "true"
spec:
  strategy:
    # The default 25% surge/unavailable rounds to 1/0 for a single replica.
    type: RollingUpdate
  template:
    metadata:
      labels:
        app.kubernetes.io/name: wordpress
    spec:
      affinity:
        podAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
            - weight: 100
              podAffinityTerm:
                topologyKey: kubernetes.io/hostname
                labelSelector:
                  matchLabels:
                    app.kubernetes.io/name: wordpress
```

Don't add a PodDisruptionBudget to a single-replica Deployment: it blocks node drains. kube-volume-handoff doesn't
use the eviction API, so a PDB would not stop it either.

## Zonal volumes

EBS and other zonal volumes have node affinity. If the new pod can't fit on any node in the volume's zone, it stays
unscheduled (`volume node affinity conflict`), and scaling down the old pod would not help. Those pods are ignored;
the cluster autoscaler should add a node in that zone instead.

## Configuration

Environment variables are documented in [`config.md`](config.md).

Kubernetes access uses the standard kubeconfig loading rules, falling back to in-cluster config.

## Running locally

```sh
DRY_RUN=true LOG_LEVEL=debug go run .
```

## Deploying

`deploy/` contains a Namespace, ServiceAccount, RBAC, and a single-replica Deployment. It ships with `DRY_RUN=true`;
flip it once the logs look right.

RBAC is cluster-wide `list`/`watch` on pods and Deployments, `get` on PVCs, and `get`/`patch` on ReplicaSets.

## CI

`.github/workflows/build.yaml` lints, tests, and builds. Pushes on `main` publish
`ghcr.io/clevyr/kube-volume-handoff:latest` (plus `sha-*` tags).
