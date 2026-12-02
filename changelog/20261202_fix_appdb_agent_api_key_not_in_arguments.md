---
kind: fix
date: 2026-12-02
---

* **MongoDBOpsManager**: Fixed an issue where the Application Database agent received the agent API key as a command-line argument, which made it visible in the process arguments. The agent now reads the key from the mounted Secret. Upgrading the operator restarts the Application Database Pods once.
