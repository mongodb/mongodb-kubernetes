---
kind: breaking
date: 2026-11-17
---

* **MongoDBSearch multi-cluster**: Removed the `operator.clusterIdentity.clusterName` Helm value and the `OPERATOR_CLUSTER_NAME` environment variable. To migrate an operator-per-cluster ("simulated multi-cluster") deployment from MCK 1.x, first apply the MCK 2.x CRDs. In each cluster, apply the identity and RBAC from `kubectl mongodb cluster generate-resources --member-cluster <name>`, register the cluster with its own operator by applying the output of `kubectl mongodb cluster generate-registration`, and set `spec.search.mode: LocalOnly` in its `OperatorConfig`. Then upgrade the operator without the removed settings. Without `LocalOnly`, the operator uses `Enabled` and does not infer a topology from the registered clusters. No changes to existing `MongoDBSearch` resources are required. The same setup works with Helm, OLM, and raw YAML installations.
