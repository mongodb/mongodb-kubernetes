### mongodb-reporter image

The reporter runs as a sidecar next to the automation agent in headless deployments (AppDB and MongoDBCommunity).
It reads the agent health status file from the shared `healthstatus` volume and writes the agent's current step,
automation config version and file time to the `agent.mongodb.com/execution` annotation of its own Pod. The operator
reads that annotation to decide when a Pod can be replaced during a rolling restart.

The container needs `POD_NAME`, `POD_NAMESPACE` and `POD_UID` from the downward API, a service account that can patch
its own Pod, and the same user as the agent container so it can read the health status file.

### Building locally

```bash
make mongodb-reporter-image                             # mongodb-kubernetes-mongodb-reporter:dev
make mongodb-reporter-image TARGETARCH=arm64 REPORTER_IMAGE=mongodb-kubernetes-mongodb-reporter:1.0.0
```
