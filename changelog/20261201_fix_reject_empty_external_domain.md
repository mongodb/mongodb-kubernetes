---
kind: fix
date: 2026-12-01
---

* **MongoDB**, **MongoDBMultiCluster**, **MongoDBOpsManager**: Fixed an issue where setting `externalAccess.externalDomain` to an empty string left deployments with hostnames that do not resolve, so they never became healthy. The field must now be non-empty. If a deployment already has an empty `externalDomain`, remove the field. This does not change any working hostname.
