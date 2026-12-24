---
kind: breaking
date: 2026-11-17
---

* **MongoDBSearch multi-cluster**: Removed the `operator.clusterIdentity.clusterName` Helm value and the `OPERATOR_CLUSTER_NAME` environment variable. The operator reads its cluster identity from the `mck-member-cluster` ConfigMap. Operator-per-cluster `MongoDBSearch` deployments now require `OperatorConfig.spec.search.mode: LocalOnly`. Existing `MongoDBSearch` specifications do not need to change.
