---
kind: breaking
date: 2026-12-17
---

* **Automatic failover default**: Disabled automatic failover for `MongoDBMultiCluster` by default in MCK 2.0. To keep it enabled when upgrading, set it as part of the upgrade itself. Helm: include `multiCluster.performFailOver=true` in the values or `--set` flags used for the 2.0 upgrade. OLM: set the `Subscription` `spec.config.env` entry `PERFORM_FAILOVER` to the string `'true'` before the upgrade is allowed to proceed. Raw manifests and OpenShift: add `PERFORM_FAILOVER` with the string value `'true'` to the operator `Deployment` env in the 2.0 YAML you apply, or in a patch applied on top of it; changing only the existing live `Deployment` is not enough, because applying the 2.0 YAML overwrites it.
