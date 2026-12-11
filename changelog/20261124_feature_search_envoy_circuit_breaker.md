---
kind: feature
date: 2026-11-24
---

* **Search Envoy circuit breaker**: `MongoDBSearch` now accepts `spec.clusters[].loadBalancer.managed.circuitBreaker` to set the managed Envoy load balancer's `maxConnections`, `maxPendingRequests` and `maxRequests` per mongot cluster (default 1024 each) and its retry budget. Retries are now limited by that budget: 20% of active plus pending requests, with a floor of `retryBudget.minRetryConcurrency`, which defaults to `maxRequests` / 4 (rounded down, at least 1). Previously Envoy allowed only 3 concurrent retries per mongot cluster, so under load some requests failed without being retried; with the defaults, it now allows 256 to 409.
