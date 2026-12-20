---
title: Community operator owns its Secrets
kind: fix
date: 2026-12-01
---

* **MongoDBCommunity**: The operator checks ownership before changing or removing an existing connection string, TLS, or SCRAM credentials `Secret`. Generated connection string `Secret` names include a suffix to avoid collisions. If your application uses a generated name, check the name of the `Secret` before updating your application configuration. To choose a stable name, set `users[i].connectionStringSecretName`. Service Binding still looks for the previous default name and cannot find newly generated connection string `Secrets`. Give each resource its own `agentCertificateSecret` to avoid conflicts. If the operator refuses SCRAM credentials from a version earlier than 1.0.0, confirm that the user password is available before deleting the credentials `Secret` so the operator can recreate it.
* **MongoDBOpsManager**, **AppDB**: The operator refuses to use AppDB SCRAM credentials it does not control. If it refuses credentials from a version earlier than 1.0.0, confirm that the user password is available before deleting the credentials `Secret` so the operator can recreate it.
