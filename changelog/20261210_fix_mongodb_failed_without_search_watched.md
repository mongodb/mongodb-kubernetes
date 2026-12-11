---
kind: fix
date: 2026-12-10
---

* **MongoDB**: Fixed an issue where replica sets and sharded clusters went to `Failed` when `operator.watchedResources` did not include `mongodbsearch`, even if MongoDB Search was not used.
