"""
A static-ga AppDB rolls out a template change one pod at a time. AppDB has no Ops Manager to report the agent state, so
the mongodb-reporter sidecar writes it to each pod and the operator replaces a pod only once its agent waits for it.

The prerequisites are those of om_appdb_mongodb_proxy.py plus MDB_MONGODB_REPORTER_IMAGE.
"""

import json
import os
import time
from typing import Optional

import pymongo
from kubernetes import client
from kubetester import pod_is_ready, try_load, wait_until
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.mongodb_proxy import proxy_helm_values, proxy_image, run_operator_in_cluster
from kubetester.operator import Operator
from kubetester.opsmanager import MongoDBOpsManager
from kubetester.phase import Phase
from pytest import fixture, mark
from tests.conftest import get_default_operator, local_operator

OM_RESOURCE_NAME = "om-restart"
REPORTER_CONTAINER = "mongodb-reporter"
EXECUTION_ANNOTATION = "agent.mongodb.com/execution"
REPLACEMENT_STEPS = {"StopForNodeReplacement", "WaitNodeReplacement"}


@fixture(scope="module", autouse=True)
def default_operator(namespace: str, operator_installation_config: dict[str, str]) -> Operator:
    proxy = proxy_image()
    reporter = os.environ.get("MDB_MONGODB_REPORTER_IMAGE")
    assert proxy and reporter, "MDB_MONGODB_PROXY_IMAGE and MDB_MONGODB_REPORTER_IMAGE must be set"
    assert operator_installation_config.get(
        "agent.customAgentUrl"
    ), "pass --param mdb_custom_agent_url=<agent tarball URL> with an agent that supports node replacement"
    config = {
        **operator_installation_config,
        **proxy_helm_values(proxy),
        "mongodbReporter.image": reporter,
        "operator.mdbDefaultArchitecture": "static-ga",
    }
    operator = get_default_operator(namespace, config)
    if local_operator():
        run_operator_in_cluster(namespace)
    return operator


@fixture(scope="module")
def ops_manager(namespace: str, custom_version: Optional[str], custom_appdb_version: str) -> MongoDBOpsManager:
    resource = MongoDBOpsManager.from_yaml(
        yaml_fixture("om_ops_manager_basic.yaml"), name=OM_RESOURCE_NAME, namespace=namespace
    )
    resource.set_version(custom_version)
    resource.set_appdb_version(custom_appdb_version)
    resource["metadata"].setdefault("annotations", {})["mongodb.com/v1.architecture"] = "static-ga"
    try_load(resource)
    return resource


def appdb_pods(ops_manager: MongoDBOpsManager) -> dict:
    """Lists the AppDB pods by the StatefulSet selector, so a pod being replaced is simply missing."""
    sts = ops_manager.read_appdb_statefulset()
    selector = ",".join(f"{k}={v}" for k, v in sts.spec.selector.match_labels.items())
    pods = client.CoreV1Api().list_namespaced_pod(ops_manager.namespace, label_selector=selector).items
    return {pod.metadata.name: pod for pod in pods}


def execution(pod) -> dict:
    value = (pod.metadata.annotations or {}).get(EXECUTION_ANNOTATION)
    return json.loads(value) if value else {}


def replica_set_status(ops_manager: MongoDBOpsManager) -> dict:
    return ops_manager.get_appdb_tester(authenticate=True).client.admin.command(
        "replSetGetStatus", read_preference=pymongo.ReadPreference.PRIMARY
    )


def primary_pod_name(status: dict) -> str:
    member = next(m for m in status["members"] if m["stateStr"] == "PRIMARY")
    return member["name"].split(".")[0]


@mark.e2e_om_appdb_static_ga_rolling_restart
def test_create_ops_manager(ops_manager: MongoDBOpsManager):
    ops_manager.update()
    ops_manager.om_status().assert_reaches_phase(Phase.Running, timeout=1800)
    ops_manager.appdb_status().assert_reaches_phase(Phase.Running, timeout=900)


@mark.e2e_om_appdb_static_ga_rolling_restart
def test_appdb_runs_the_reporter(ops_manager: MongoDBOpsManager):
    sts = ops_manager.read_appdb_statefulset()
    assert sts.spec.update_strategy.type == "OnDelete"
    assert REPORTER_CONTAINER in [c.name for c in sts.spec.template.spec.containers]

    def every_pod_reports():
        missing = [name for name, pod in appdb_pods(ops_manager).items() if not execution(pod)]
        return not missing, f"pods without {EXECUTION_ANNOTATION}: {missing}"

    wait_until(every_pod_reports, timeout=120, sleep_time=5, msg="the reporter to annotate every AppDB pod")


@mark.e2e_om_appdb_static_ga_rolling_restart
def test_template_change_replaces_one_pod_at_a_time(ops_manager: MongoDBOpsManager):
    before = appdb_pods(ops_manager)
    uids = {name: pod.metadata.uid for name, pod in before.items()}
    status_before = replica_set_status(ops_manager)
    primary = primary_pod_name(status_before)
    revision_before = ops_manager.read_appdb_statefulset().status.update_revision

    ops_manager.load()
    ops_manager["spec"]["applicationDatabase"]["podSpec"] = {
        "podTemplate": {"metadata": {"annotations": {"kube-538/rollout": str(time.time())}}}
    }
    ops_manager.update()

    max_unavailable = 0
    max_replacing = 0
    replacement_steps = {name: set() for name in uids}

    def all_replaced():
        nonlocal max_unavailable, max_replacing
        pods = appdb_pods(ops_manager)
        unavailable = replacing = 0
        for name, uid in uids.items():
            pod = pods.get(name)
            step = execution(pod).get("step") if pod is not None and pod.metadata.uid == uid else None
            if step in REPLACEMENT_STEPS:
                replacement_steps[name].add(step)
            if pod is None or pod.metadata.deletion_timestamp or (pod.metadata.uid != uid and not pod_is_ready(pod)):
                unavailable += 1
            # The agent stops mongod before it waits, so an original member in a replacement step is already down.
            if pod is None or pod.metadata.deletion_timestamp or step in REPLACEMENT_STEPS:
                replacing += 1
        max_unavailable = max(max_unavailable, unavailable)
        max_replacing = max(max_replacing, replacing)
        left = [name for name, uid in uids.items() if name not in pods or pods[name].metadata.uid == uid]
        return not left and unavailable == 0, f"pods not replaced yet: {left}"

    wait_until(all_replaced, timeout=1800, sleep_time=2, msg="every AppDB pod to be replaced")
    ops_manager.appdb_status().assert_reaches_phase(Phase.Running, timeout=900)

    revision = ops_manager.read_appdb_statefulset().status.update_revision
    assert (
        revision != revision_before
    ), f"StatefulSet revision is still {revision}, the template change did not roll out"
    stale = {
        name: pod.metadata.labels.get("controller-revision-hash")
        for name, pod in appdb_pods(ops_manager).items()
        if pod.metadata.labels.get("controller-revision-hash") != revision
    }
    assert not stale, f"pods not on revision {revision}: {stale}"

    assert max_unavailable <= 1, f"{max_unavailable} AppDB pods were missing or not ready at the same time"
    assert max_replacing <= 1, f"{max_replacing} AppDB members were being replaced at the same time"
    not_parked = [name for name, steps in replacement_steps.items() if not steps]
    assert not not_parked, f"pods {not_parked} were replaced before their agent waited for it"

    status_after = replica_set_status(ops_manager)
    assert (
        status_after["term"] - status_before["term"] <= 1
    ), f"term went from {status_before['term']} to {status_after['term']}, the primary must step down at most once"
    created = {name: pod.metadata.creation_timestamp for name, pod in appdb_pods(ops_manager).items()}
    after_primary = [name for name, ts in created.items() if name != primary and ts >= created[primary]]
    assert not after_primary, f"primary {primary} was not replaced last: {after_primary} were created after it"
