---
kind: feature
date: 2026-07-17
---

* **Multi-cluster**: The operator now discovers member clusters by reading `MemberCluster` CRs and their per-cluster credential Secrets from its own namespace, building one API client per cluster. This replaces the monolithic multi-cluster kubeconfig Secret and the `mongodb-kubernetes-operator-member-list` ConfigMap, which are no longer read. Changes are applied without restarting the operator: adding a `MemberCluster` CR registers the cluster, changing its spec or rotating or creating its credential Secret rebuilds the cluster's client, and deleting the CR removes the cluster. The outcome is reported in the `Registered` condition in the `MemberCluster` status.
