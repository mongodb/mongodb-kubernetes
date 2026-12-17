"""Helpers shared by the e2e tests of the mongodb-proxy: the replica set test and the Ops Manager test."""

import json
import os
import time

from kubernetes.client.rest import ApiException
from kubetester.kubetester import KubernetesTester, run_periodically

PROXY_SOCKET = "/var/run/mongodb-proxy/proxy.sock"
PROXY_ADDRESS = f"unix://{PROXY_SOCKET}"
AGENT_CONTAINER = "mongodb-agent"
DATABASE_CONTAINER = "mongodb-enterprise-database"


def proxy_image() -> str:
    image = os.environ.get("MDB_MONGODB_PROXY_IMAGE")
    if not image:
        raise RuntimeError("MDB_MONGODB_PROXY_IMAGE is not set")
    return image


def proxy_helm_values(image: str) -> dict[str, str]:
    """The Helm value that makes the chart pass `image` to the operator unchanged."""
    return {"mongodbProxy.image": image}


def run_operator_in_cluster(namespace: str, timeout_seconds: int = 180):
    apps = KubernetesTester.clients("appsv1")
    name = "mongodb-kubernetes-operator"
    apps.patch_namespaced_deployment_scale(name, namespace, {"spec": {"replicas": 1}})
    deadline = time.time() + timeout_seconds
    while time.time() < deadline:
        if apps.read_namespaced_deployment(name, namespace).status.ready_replicas == 1:
            return
        time.sleep(2)
    raise Exception(f"The operator did not become ready in {timeout_seconds}s")


def read_processes(pod: str, namespace: str, container: str) -> list[str]:
    """Returns the names of the processes visible in the container."""
    out = KubernetesTester.run_command_in_pod_container(
        pod,
        namespace,
        ["bash", "-c", 'for p in /proc/[0-9]*; do cat "$p/comm" 2>/dev/null; done'],
        container=container,
    )
    return [line.strip() for line in out.splitlines() if line.strip()]


def query_proxy(pod: str, namespace: str, api_client=None) -> dict:
    """Asks the proxy for its state from the agent container, the way the agent does it: over the socket."""
    # The status code is appended on a line of its own. The Kubernetes client turns an output that is only JSON into a
    # dict and returns its Python repr, which json.loads cannot read; the extra line keeps the output a plain string.
    out = KubernetesTester.run_command_in_pod_container(
        pod,
        namespace,
        ["curl", "-sS", "--unix-socket", PROXY_SOCKET, "-w", "\n%{http_code}", "http://proxy/v1/process"],
        container=AGENT_CONTAINER,
        api_client=api_client,
    )
    payload, _, status = out.rpartition("\n")
    assert status == "200", f"{pod}: the proxy answered {status}: {payload}"
    return json.loads(payload)


def wait_for_sharded_proxies(mdb, namespace: str, member_clients) -> None:
    targets = []
    for member in member_clients:
        pods = [
            mdb.shard_pod_name(shard_idx, member_idx, member.cluster_index)
            for shard_idx in range(mdb["spec"]["shardCount"])
            for member_idx in range(mdb.shard_members_in_cluster(member.cluster_name))
        ]
        pods += [
            mdb.config_srv_pod_name(member_idx, member.cluster_index)
            for member_idx in range(mdb.config_srv_members_in_cluster(member.cluster_name))
        ]
        pods += [
            mdb.mongos_pod_name(member_idx, member.cluster_index)
            for member_idx in range(mdb.mongos_members_in_cluster(member.cluster_name))
        ]
        targets.extend((pod, member.api_client) for pod in pods)
    wait_for_proxies(namespace, targets)


def wait_for_proxies(namespace: str, targets) -> None:
    def serving():
        for pod, api_client in targets:
            try:
                status = query_proxy(pod, namespace, api_client=api_client)
            except ApiException as exc:
                return False, f"{pod}: {exc}"
            except AssertionError as exc:
                return False, str(exc)
            if status.get("state") != "running" or status.get("role") != "main":
                return False, f"{pod} {status}"
        return True

    run_periodically(serving, sleep_time=3, timeout=600, msg="every proxy to run its main process")


def mongod_identity(pod: str, namespace: str) -> str:
    """Returns "<pid>:<start time>" of mongod in the database container, empty when it is not running.

    The pid alone can repeat after a restart, so the start time is part of the identity.
    """
    out = KubernetesTester.run_command_in_pod_container(
        pod,
        namespace,
        [
            "bash",
            "-c",
            'for p in /proc/[0-9]*; do if [ "$(cat "$p/comm" 2>/dev/null)" = mongod ]; then '
            'echo "${p#/proc/}:$(cut -d" " -f22 "$p/stat")"; fi; done',
        ],
        container=DATABASE_CONTAINER,
    )
    return out.strip()


def wait_until(description: str, check, timeout_seconds: int = 600, interval_seconds: int = 3):
    deadline = time.time() + timeout_seconds
    while time.time() < deadline:
        if check():
            return
        time.sleep(interval_seconds)
    raise Exception(f"Timed out after {timeout_seconds}s waiting for: {description}")


def proxy_log(pod: str, namespace: str) -> list[dict]:
    """Returns the log entries of the proxy in the current database container (the mongod lines are left out)."""
    raw = KubernetesTester.clients("corev1").read_namespaced_pod_log(pod, namespace, container=DATABASE_CONTAINER)
    entries = []
    for line in raw.splitlines():
        try:
            entry = json.loads(line)
        except ValueError:
            continue
        if entry.get("component") == "proxy":
            entries.append(entry)
    return entries


def proxy_events(pod: str, namespace: str, message: str) -> list[dict]:
    return [e for e in proxy_log(pod, namespace) if e["msg"] == message]


def restart_counts(pod: str, namespace: str) -> dict[str, int]:
    current = KubernetesTester.clients("corev1").read_namespaced_pod(pod, namespace)
    return {c.name: c.restart_count for c in current.status.container_statuses}


def wait_for_new_mongod(pod: str, namespace: str, old_identity: str, timeout_seconds: int = 600):
    """Waits until the pod runs a mongod other than old_identity and the proxy reports it running."""

    def restarted() -> bool:
        try:
            identity = mongod_identity(pod, namespace)
            return bool(identity) and identity != old_identity and query_proxy(pod, namespace)["state"] == "running"
        except (ApiException, AssertionError):
            return False

    wait_until(f"{pod} to run a new mongod", restarted, timeout_seconds)


def post_to_proxy(pod: str, namespace: str, path: str, body: dict) -> tuple[int, dict]:
    """POSTs a JSON body to the proxy from the agent container, the way the agent does, and returns (status, body)."""
    out = KubernetesTester.run_command_in_pod_container(
        pod,
        namespace,
        [
            "curl",
            "-sS",
            "--unix-socket",
            PROXY_SOCKET,
            "-X",
            "POST",
            "-H",
            "Content-Type: application/json",
            "--data",
            json.dumps(body),
            "-w",
            "\n%{http_code}",
            f"http://proxy{path}",
        ],
        container=AGENT_CONTAINER,
    )
    payload, _, status = out.rpartition("\n")
    return int(status), json.loads(payload) if payload.strip() else {}
