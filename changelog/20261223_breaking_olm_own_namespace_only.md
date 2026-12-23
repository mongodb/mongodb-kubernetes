---
kind: breaking
date: 2026-12-23
---

* **OLM namespace scope**: Removed support for the `SingleNamespace` and `AllNamespaces` OLM installation modes; only `OwnNamespace` is supported. Before upgrading, set the `OperatorGroup`'s `spec.targetNamespaces` to a list containing only the namespace where the `Subscription` and operator are installed. Existing workloads in other namespaces are not migrated automatically. Helm and raw YAML installations are unaffected.
