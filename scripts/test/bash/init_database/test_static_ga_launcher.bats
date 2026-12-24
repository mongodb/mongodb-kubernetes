#!/usr/bin/env bats
#
# Shell tests for the static-ga changes in the init-database image content:
# agent-launcher.sh, agent-launcher-lib.sh and probe.sh.
#
# The tests run the real scripts against a fixture filesystem. Container-only paths are rewritten
# to the fixture, so the scripts execute their real control flow.

setup() {
    export FIXTURE_ROOT="${BATS_TEST_TMPDIR}/fixture"
    export CAPTURE_FILE="${FIXTURE_ROOT}/agent-args"
    export MMS_HOME="${FIXTURE_ROOT}/home"
    export MMS_LOG_DIR="${FIXTURE_ROOT}/logs"
    export MMS_DOWNLOAD_BASE="${FIXTURE_ROOT}/download"
    export BASE_URL="https://ops-manager.example.com"
    export GROUP_ID="project"
    export MDB_STATIC_CONTAINERS_ARCHITECTURE=""
    unset MDB_AGENT_HOSTNAME_OVERRIDE
    export MDB_LOG_FILE_AGENT_LAUNCHER_SCRIPT="${MMS_LOG_DIR}/agent-launcher-script.log"
    export MDB_LOG_FILE_AUTOMATION_AGENT_VERBOSE="${MMS_LOG_DIR}/verbose.log"
    export MDB_LOG_FILE_AUTOMATION_AGENT="${MMS_LOG_DIR}/agent.log"
    export MDB_LOG_FILE_MONITORING_AGENT="${MMS_LOG_DIR}/monitoring.log"
    export MDB_LOG_FILE_BACKUP_AGENT="${MMS_LOG_DIR}/backup.log"
    export MDB_LOG_FILE_MONGODB="${MMS_LOG_DIR}/mongodb.log"
    export MDB_LOG_FILE_MONGODB_AUDIT="${MMS_LOG_DIR}/audit.log"
    mkdir -p "${FIXTURE_ROOT}"/{bin,scripts/config,agent,tools,data,journal,tmp,mmshome,varlibmms,home/files,download,logs}
    : > "${FIXTURE_ROOT}/ps-output"
    : > "${FIXTURE_ROOT}/tail-calls"

    # The id command reports 0, which is in /etc/passwd, so the launcher does not need libnss_wrapper.
    printf '#!/bin/sh\nprintf "0\\n"\n' > "${FIXTURE_ROOT}/bin/id"
    cat > "${FIXTURE_ROOT}/bin/ps" <<'PSSTUB'
#!/bin/sh
if [ "${1:-}" = "-eo" ] && [ "${2:-}" = "args=" ]; then
    sed 's/^[^[:space:]]*[[:space:]]*[^[:space:]]*[[:space:]]*//' "${FIXTURE_ROOT}/ps-output"
else
    cat "${FIXTURE_ROOT}/ps-output"
fi
PSSTUB
    printf '#!/bin/sh\nfor arg in "$@"; do printf "%%s\\n" "${arg}" >> "${FIXTURE_ROOT}/tail-calls"; done\nexit 0\n' > "${FIXTURE_ROOT}/bin/tail"
    printf '#!/bin/sh\nprintf "pod-0\\n"\n' > "${FIXTURE_ROOT}/bin/hostname"
    printf '#!/bin/sh\nprintf "%%s\\n" "$@" > "${CAPTURE_FILE}"\nsleep "${FAKE_AGENT_SLEEP:-0}"\nexit "${FAKE_AGENT_EXIT:-0}"\n' > "${FIXTURE_ROOT}/agent/mongodb-agent"
    printf '#!/bin/sh\nprintf "%%s\\n" "$$" > "${FIXTURE_ROOT}/mongod-pid"\ntrap '"'"'printf "terminated\\n" > "${FIXTURE_ROOT}/mongod-terminated"; exit 0'"'"' TERM\nwhile true; do sleep 0.2; done\n' > "${FIXTURE_ROOT}/bin/fake-mongod"
    touch "${FIXTURE_ROOT}/tools/"{mongoimport,mongodump,mongorestore,mongoexport}
    chmod +x "${FIXTURE_ROOT}/bin/"* "${FIXTURE_ROOT}/agent/mongodb-agent"
    export PATH="${FIXTURE_ROOT}/bin:${PATH}"

    # The cleanup driver calls the real cleanup function from the real library.
    cat > "${FIXTURE_ROOT}/cleanup-driver.sh" <<'DRIVER'
#!/usr/bin/env bash
set -Eou pipefail
source "${FIXTURE_ROOT}/scripts/agent-launcher-lib.sh"

# Every background process redirects its output, so none of them holds the pipe that the test reads.
sleep 300 >/dev/null 2>&1 &
agentPid=$!

# The mongod process is orphaned on purpose. cleanup waits for its process entry to disappear, and a
# zombie child would keep that entry until this script reaps it.
( "${FIXTURE_ROOT}/bin/fake-mongod" >/dev/null 2>&1 & ) &
for _ in $(seq 1 100); do
    [ -s "${FIXTURE_ROOT}/mongod-pid" ] && break
    sleep 0.1
done
mongodPid="$(cat "${FIXTURE_ROOT}/mongod-pid")"
printf '%s\n' "${mongodPid}" > "${FIXTURE_ROOT}/data/mongod.lock"

cleanup
printf 'cleanup-finished\n'

for _ in $(seq 1 30); do
    [ -f "${FIXTURE_ROOT}/mongod-terminated" ] && break
    sleep 0.1
done
if [ -f "${FIXTURE_ROOT}/mongod-terminated" ]; then
    printf 'mongod-terminated\n'
else
    printf 'mongod-alive\n'
fi
cat "${MDB_LOG_FILE_AGENT_LAUNCHER_SCRIPT}" 2>/dev/null || true
DRIVER
    chmod +x "${FIXTURE_ROOT}/cleanup-driver.sh"

    # Rewrite the container-only filesystem roots in test copies, then execute the real control flow.
    python3 - <<'PY'
import os
import pathlib
import re
import subprocess

root = pathlib.Path(os.environ["FIXTURE_ROOT"])
# Every container-only root maps to a fixture directory. The names have no shared substring, so one
# replacement never rewrites the result of another.
mapping = {
    "var/lib/mongodb-automation": "varlibmms",
    "mongodb-automation": "mmshome",
    "opt/scripts": "scripts",
    "agent": "agent",
    "tools": "tools",
    "proc": "proc",
    "data": "data",
    "tmp": "tmp",
    "journal": "journal",
}
pattern = re.compile(r"/(" + "|".join(re.escape(key) for key in sorted(mapping, key=len, reverse=True)) + r")(?![A-Za-z0-9_-])")

# Bash before 4.0 has no "&>>" redirect, so the library cannot be parsed by the bash that macOS ships.
# "&>>" appends stdout and stderr to the log file, and ">>" keeps stdout there. The assertions read
# the log, so the control flow under test is the same.
version = subprocess.run(["bash", "-c", 'echo "${BASH_VERSINFO[0]}"'], capture_output=True, text=True).stdout.strip()
old_bash = version.isdigit() and int(version) < 4

for name in ("agent-launcher.sh", "agent-launcher-lib.sh", "probe.sh"):
    source = pathlib.Path("docker/mongodb-kubernetes-init-database/content/" + name).read_text()
    source = pattern.sub(lambda match: str(root / mapping[match.group(1)]), source)
    if old_bash:
        source = source.replace("&>>", ">>")
    (root / "scripts" / name).write_text(source)
PY
    chmod +x "${FIXTURE_ROOT}/scripts/"*.sh
}

teardown() {
    if [ -s "${FIXTURE_ROOT}/mongod-pid" ]; then
        kill "$(cat "${FIXTURE_ROOT}/mongod-pid")" 2>/dev/null || true
    fi
}

@test "static-ga starts the agent from the agent image with the settings file" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="static-ga"
    run bash "${FIXTURE_ROOT}/scripts/agent-launcher.sh"
    [ "${status}" -eq 0 ]
    [ "$(cat "${CAPTURE_FILE}")" = $'-f\n/etc/mongodb-agent/automation-agent.conf' ]
}

@test "static-ga reports the agent exit status because it waits for the agent only" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="static-ga"
    export FAKE_AGENT_EXIT="3"
    run bash "${FIXTURE_ROOT}/scripts/agent-launcher.sh"
    [ "${status}" -eq 3 ]
}

@test "legacy static waits for every child and reports success" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="true"
    export FAKE_AGENT_EXIT="3"
    printf 'root 1 mongodb_marker\n' > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/agent-launcher.sh"
    [ "${status}" -eq 0 ]
}

@test "static-ga does not tail the mongod log" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="static-ga"
    run bash "${FIXTURE_ROOT}/scripts/agent-launcher.sh"
    [ "${status}" -eq 0 ]
    ! grep -q "${MDB_LOG_FILE_MONGODB}" "${FIXTURE_ROOT}/tail-calls"
}

@test "legacy static tails the mongod log" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="true"
    printf 'root 1 mongodb_marker\n' > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/agent-launcher.sh"
    [ "${status}" -eq 0 ]
    grep -q "${MDB_LOG_FILE_MONGODB}" "${FIXTURE_ROOT}/tail-calls"
}

@test "static-ga skips the mongod tool symlinks" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="static-ga"
    run bash "${FIXTURE_ROOT}/scripts/agent-launcher.sh"
    [ "${status}" -eq 0 ]
    [[ "${output}" == *"Skipping creating symlinks because static-ga uses the tools from the agent image"* ]]
    [ ! -d "${MMS_DOWNLOAD_BASE}/mongod/bin" ]
}

@test "legacy static creates the mongod tool symlinks" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="true"
    printf 'root 1 mongodb_marker\n' > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/agent-launcher.sh"
    [ "${status}" -eq 0 ]
    [[ "${output}" == *"Mongod PID: 1"* ]]
    [ -L "${MMS_DOWNLOAD_BASE}/mongod/bin/mongod" ]
    [ "$(readlink "${MMS_DOWNLOAD_BASE}/mongod/bin/mongod")" = "${FIXTURE_ROOT}/proc/1/root/bin/mongod" ]
    [ "$(readlink "${MMS_DOWNLOAD_BASE}/mongod/bin/mongoimport")" = "${FIXTURE_ROOT}/tools/mongoimport" ]
}

@test "the static-ga probe accepts the agent process only" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="static-ga"
    printf 'root 1 mongod --config /etc/mongod.conf\n' > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/probe.sh"
    [ "${status}" -ne 0 ]
    printf 'root 1 %s/agent/mongodb-agent\n' "${FIXTURE_ROOT}" > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/probe.sh"
    [ "${status}" -eq 0 ]
}

@test "the legacy probe accepts the agent or the mongod process" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="true"
    printf 'root 1 mongod --config /etc/mongod.conf\n' > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/probe.sh"
    [ "${status}" -eq 0 ]
    printf 'root 1 %s/agent/mongodb-agent -f /etc/mongodb-agent/automation-agent.conf\n' "${FIXTURE_ROOT}" > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/probe.sh"
    [ "${status}" -eq 0 ]
    : > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/probe.sh"
    [ "${status}" -ne 0 ]
}

@test "the non-static probe accepts mongodb-mms-automation-agent or mongod" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE=""
    printf 'root 1 /mongodb-automation/files/mongodb-mms-automation-agent -f /etc/mongodb-agent/automation-agent.conf\n' > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/probe.sh"
    [ "${status}" -eq 0 ]
    printf 'root 1 /var/lib/mongodb-mms-automation/mongod/bin/mongod -f /data/automation-mongod.conf\n' > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/probe.sh"
    [ "${status}" -eq 0 ]
    : > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/probe.sh"
    [ "${status}" -ne 0 ]
}

@test "the probe ignores jq and tail substrings in agent arguments" {
    for arch in "static-ga" "true"; do
        export MDB_STATIC_CONTAINERS_ARCHITECTURE="${arch}"
        printf 'root 1 %s/agent/mongodb-agent -f /etc/mongodb-agent/automation-agent.conf -overrideLocalHost=sh-config-0-0-svc.a-1797442280-y4sqdcvpjqz.svc.cluster.local\n' "${FIXTURE_ROOT}" > "${FIXTURE_ROOT}/ps-output"
        run bash "${FIXTURE_ROOT}/scripts/probe.sh"
        [ "${status}" -eq 0 ]

        printf 'root 1 %s/agent/mongodb-agent -f /etc/mongodb-agent/automation-agent.conf -overrideLocalHost=pod-0-svc.tail-ns.svc.cluster.local\n' "${FIXTURE_ROOT}" > "${FIXTURE_ROOT}/ps-output"
        run bash "${FIXTURE_ROOT}/scripts/probe.sh"
        [ "${status}" -eq 0 ]
    done

    export MDB_STATIC_CONTAINERS_ARCHITECTURE=""
    printf 'root 1 /mongodb-automation/files/mongodb-mms-automation-agent -overrideLocalHost=pod-0-svc.a-1797442280-y4sqdcvpjqz.svc.cluster.local\n' > "${FIXTURE_ROOT}/ps-output"
    run bash "${FIXTURE_ROOT}/scripts/probe.sh"
    [ "${status}" -eq 0 ]
}

@test "the probe does not match helper processes whose arguments mention mongodb" {
    for arch in "static-ga" "true" ""; do
        export MDB_STATIC_CONTAINERS_ARCHITECTURE="${arch}"
        cat > "${FIXTURE_ROOT}/ps-output" <<'PS'
root 1 bash -c tail -F -n0 /var/log/mongodb-mms-automation/mongodb.log mongodb_marker
root 2 tail -F -n0 /var/log/mongodb-mms-automation/mongodb.log mongodb_marker
root 3 jq --unbuffered --null-input -c --raw-input inputs | {"logType": "mongodb", "contents": .}
root 4 /mnt/proxy/proxy -listen unix:///var/run/mongodb-proxy/proxy.sock
root 5 grep mongodb-agent
PS
        run bash "${FIXTURE_ROOT}/scripts/probe.sh"
        [ "${status}" -ne 0 ]
    done
}

@test "the static-ga cleanup leaves the mongod process to the proxy" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="static-ga"
    run bash "${FIXTURE_ROOT}/cleanup-driver.sh"
    [ "${status}" -eq 0 ]
    [[ "${output}" == *"mongod is stopped by the mongodb-proxy. Automation agent process is shutdown"* ]]
    [[ "${output}" == *"mongod-alive"* ]]
}

@test "the legacy cleanup stops the mongod process from the lock file" {
    export MDB_STATIC_CONTAINERS_ARCHITECTURE="true"
    run bash "${FIXTURE_ROOT}/cleanup-driver.sh"
    [ "${status}" -eq 0 ]
    [[ "${output}" == *"Mongod and automation agent processes are shutdown"* ]]
    [[ "${output}" == *"mongod-terminated"* ]]
}
