#!/usr/bin/env bash
set -Eeou pipefail

check_process() {
  local pattern=${1}
  # Match only argv[0] so command arguments (such as log paths or -overrideLocalHost
  # containing "jq" or "tail") never cause false positives or false negatives.
  # shellcheck disable=SC2009
  ps -eo args= | grep -E "^[[:space:]]*([^[:space:]]*/)?${pattern}([[:space:]]|$)"
}

check_agent_alive() {
    if [ -n "${MDB_STATIC_CONTAINERS_ARCHITECTURE:-}" ]; then
        # Static containers (both legacy static and static-ga) run the Agent binary at /agent/mongodb-agent.
        check_process 'mongodb-agent'
    else
        check_process 'mongodb-mms-aut[^[:space:]]*'
    fi
}

check_mongod_alive() {
  check_process 'mongod'
}

check_mongos_alive() {
    check_process 'mongos'
}

check_mongo_process_alive() {
    # the mongod process pid might not always exist
    # 1. when the container is being created the mongod package needs to be
    #    downloaded. the agent will wait for 1 hour before giving up.
    # 2. the mongod process might be getting updated, we'll set a
    #    failureThreshold on the livenessProbe to a few minutes before we
    #    give up.

    check_mongod_alive || check_mongos_alive
}

# One of 2 conditions is sufficient to state that a Pod is "Alive":
#
# 1. There is an agent process running
# 2. There is a `mongod` or `mongos` process running
#
# In static-ga mongod runs in the database container without a shared process namespace, so this container can
# only observe the agent.
if [ "${MDB_STATIC_CONTAINERS_ARCHITECTURE:-}" = "static-ga" ]; then
    check_agent_alive
else
    check_agent_alive || check_mongo_process_alive
fi
