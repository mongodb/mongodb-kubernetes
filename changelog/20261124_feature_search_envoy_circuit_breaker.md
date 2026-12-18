---
kind: feature
date: 2026-11-24
---

* **Search Envoy circuit breaker**: `MongoDBSearch` now accepts `spec.clusters[].loadBalancer.managed.circuitBreaker` to set the managed Envoy load balancer's `maxConnections`, `maxPendingRequests` and `maxRequests` (default 1024 each) and `retryBudget`. Concurrent retries are capped at 20% of active plus pending requests, with a floor of `retryBudget.minRetryConcurrency` (default `maxRequests` / 4, so 256). Previously Envoy allowed only 3 concurrent retries per mongot cluster, so under load drivers got `402` instead of `489`.
