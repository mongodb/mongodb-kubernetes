---
kind: breaking
date: 2026-12-23
---

* **OLM namespace scope**: Removed support for the `SingleNamespace` and `AllNamespaces` install modes. OLM blocks the upgrade with `UnsupportedOperatorGroup` unless the `OperatorGroup` targets only the operator's namespace (`OwnNamespace`). Set `spec.targetNamespaces` to that namespace before upgrading only if the group is dedicated to MCK and all managed resources are already in that namespace. Do not retarget shared or platform-managed groups such as `global-operators`. If an in-place upgrade is not possible, [uninstall the old operator](https://olm.operatorframework.io/docs/tasks/uninstall-operator/) without deleting its CRDs or custom resources, then reinstall with `OwnNamespace` in each workload namespace where you can use a dedicated `OperatorGroup`. OLM does not move workloads between namespaces. Helm and raw YAML installations are unaffected.
