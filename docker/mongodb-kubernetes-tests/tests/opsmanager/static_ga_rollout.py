import time

import pymongo
from kubernetes import client
from kubetester import pod_is_ready, try_load, wait_until
from kubetester.kubetester import KubernetesTester
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.mongodb import MongoDB
from kubetester.opsmanager import MongoDBOpsManager
from kubetester.phase import Phase
from pymongo.errors import PyMongoError
from pytest import fail
from tests.constants import OPERATOR_NAME

STATIC_GA_ARCHITECTURE = "static-ga"
NON_STATIC_ARCHITECTURE = "non-static"
REPLICA_SET_NAME = "mdb"
AGENT_CONTAINER_NAME = "mongodb-agent"
INFRA_REVISION_ENV = "MONGODB_AGENT_INFRA_REVISION"
CUSTOM_AGENT_URL_ENV = "MDB_CUSTOM_AGENT_URL"
STOP_FOR_NODE_REPLACEMENT_STEP = "StopForNodeReplacement"
WAIT_NODE_REPLACEMENT_STEP = "WaitNodeReplacement"
# The kubelet marks a pod NotReady only after 4 failed 5 s probes, so only longer waits must show NotReady.
WAIT_NOT_READY_AFTER_SECONDS = 30

# Dev OM build that supports desiredInfraRevision; replace with a released version once OM ships the field.
DEV_OM_VERSION = "10.0.0-alpha0.489.20261106T1228Z"


def assert_custom_agent_url_configured(namespace: str):
    deployment = client.AppsV1Api().read_namespaced_deployment(OPERATOR_NAME, namespace)
    env = deployment.spec.template.spec.containers[0].env or []
    assert any(var.name == CUSTOM_AGENT_URL_ENV and var.value for var in env), (
        f"{OPERATOR_NAME} deployment has no {CUSTOM_AGENT_URL_ENV}: pass --param mdb_custom_agent_url=<agent tarball URL> "
        "after building its mongodb-agent image with the manual_release_specific_agent patch variant"
    )


def build_ops_manager(namespace: str, custom_appdb_version: str) -> MongoDBOpsManager:
    resource: MongoDBOpsManager = MongoDBOpsManager.from_yaml(
        yaml_fixture("om_ops_manager_basic.yaml"), namespace=namespace
    )
    try_load(resource)
    resource.set_version(DEV_OM_VERSION)
    resource.set_appdb_version(custom_appdb_version)
    # Non-static AppDB uses the operator's AGENT_IMAGE instead of an OM version -> agent version mapping.
    resource["metadata"].setdefault("annotations", {})["mongodb.com/v1.architecture"] = NON_STATIC_ARCHITECTURE
    return resource


def build_static_ga_replica_set(ops_manager: MongoDBOpsManager, namespace: str, version: str) -> MongoDB:
    resource = MongoDB.from_yaml(
        yaml_fixture("replica-set-for-om.yaml"),
        namespace=namespace,
        name=REPLICA_SET_NAME,
    ).configure(ops_manager, REPLICA_SET_NAME)
    resource.set_version(version)

    try_load(resource)
    resource["metadata"].setdefault("annotations", {})["mongodb.com/v1.architecture"] = STATIC_GA_ARCHITECTURE
    return resource


def wait_for_execution_steps(replica_set: MongoDB):
    def reports_execution_step():
        try:
            automation_status = replica_set.get_om_tester().api_get_automation_status()
        except Exception as e:
            return False, f"automationStatus is not available: {e}"
        steps = {
            process.get("name"): process["execution"]["step"]
            for process in automation_status.get("processes", [])
            if isinstance(process.get("execution"), dict) and "step" in process["execution"]
        }
        return bool(steps), f"reported steps: {steps}"

    try:
        wait_until(
            reports_execution_step,
            timeout=600,
            sleep_time=5,
            msg="Ops Manager to report an execution step in automationStatus",
        )
    except AssertionError:
        fail(
            "Ops Manager never reported `execution` in automationStatus during the deployment; "
            "the OM build lacks the execution API (KUBE-549)"
        )


def assert_on_delete_update_strategy(replica_set: MongoDB):
    update_strategy = replica_set.read_statefulset().spec.update_strategy
    # OnDelete keeps Kubernetes from rolling pods itself; only the operator's restart coordinator replaces them.
    assert update_strategy and update_strategy.type == "OnDelete", (
        f"StatefulSet {REPLICA_SET_NAME} update strategy is {update_strategy and update_strategy.type!r}, "
        "static-ga members must be replaced one at a time by the operator"
    )


def assert_infra_revisions_match(replica_set: MongoDB, namespace: str) -> str:
    """Asserts that each member's infra revision env, the automation config desiredInfraRevision and the StatefulSet
    status.updateRevision agree, and returns that revision."""
    update_revision = replica_set.read_statefulset().status.update_revision
    assert update_revision, f"StatefulSet {REPLICA_SET_NAME} has no status.updateRevision"

    processes = replica_set.get_automation_config_tester().automation_config["processes"]

    for idx in range(replica_set.get_members()):
        pod_name = f"{REPLICA_SET_NAME}-{idx}"

        infra_revision = KubernetesTester.run_command_in_pod_container(
            pod_name, namespace, ["printenv", INFRA_REVISION_ENV], container=AGENT_CONTAINER_NAME
        ).strip()
        assert infra_revision, f"{INFRA_REVISION_ENV} is not set on the mongodb-agent container of pod {pod_name}"

        matching = [p for p in processes if p["name"] in (pod_name, f"k8s/{namespace}/{pod_name}")]
        assert len(matching) == 1, (
            f"expected exactly one automation config process for pod {pod_name}, "
            f"got {[p['name'] for p in matching]}"
        )
        desired_infra_revision = matching[0].get("desiredInfraRevision")
        assert desired_infra_revision, f"automation config process for pod {pod_name} has no desiredInfraRevision"

        assert infra_revision == update_revision, (
            f"pod {pod_name} {INFRA_REVISION_ENV} {infra_revision!r} does not match "
            f"StatefulSet status.updateRevision {update_revision!r}"
        )
        assert desired_infra_revision == update_revision, (
            f"automation config process {matching[0]['name']!r} desiredInfraRevision {desired_infra_revision!r} "
            f"does not match StatefulSet status.updateRevision {update_revision!r}"
        )

    return update_revision


def read_replica_set_status(replica_set: MongoDB) -> dict:
    """Returns replSetGetStatus as reported by the current primary."""
    return replica_set.tester().client.admin.command("replSetGetStatus", read_preference=pymongo.ReadPreference.PRIMARY)


def primary_pod_name(status: dict) -> str:
    """Returns the pod of the member currently reported as PRIMARY."""
    member = next(m for m in status["members"] if m["stateStr"] == "PRIMARY")
    # member["name"] is the mongod host, e.g. mdb-1.mdb-svc.<namespace>.svc.cluster.local:27017.
    return member["name"].split(".")[0]


def read_member_pods(replica_set: MongoDB) -> dict:
    """Returns {pod_name: pod} for every member, mapping to None while the pod does not exist."""
    core_v1 = client.CoreV1Api()
    pods = {}
    for idx in range(replica_set.get_members()):
        pod_name = f"{REPLICA_SET_NAME}-{idx}"
        try:
            pods[pod_name] = core_v1.read_namespaced_pod(pod_name, replica_set.namespace)
        except client.ApiException as e:
            if e.status != 404:
                raise
            pods[pod_name] = None
    return pods


def count_unavailable_members(pods: dict, previous_uids: dict) -> int:
    """Counts members being replaced: pods that are missing, terminating, or recreated and not Ready yet.

    A pod that was not replaced is ignored even when its readiness probe flaps, as peers' probes do while the agents
    replan after each replacement.
    """
    return sum(
        1
        for pod_name, pod in pods.items()
        if pod is None
        or pod.metadata.deletion_timestamp
        or (pod.metadata.uid != previous_uids[pod_name] and not pod_is_ready(pod))
    )


def read_automation_steps(replica_set: MongoDB) -> dict:
    """Returns {pod_name: execution step} of the automation processes, whatever their k8s/<namespace>/ prefix."""
    automation_status = replica_set.get_om_tester().api_get_automation_status()
    return {
        process["name"].split("/")[-1]: process["execution"]["step"]
        for process in automation_status.get("processes", [])
        if isinstance(process.get("execution"), dict) and "step" in process["execution"]
    }


def mongod_accepts_connections(namespace: str, pod_name: str) -> bool:
    mongo_client = pymongo.MongoClient(
        f"{pod_name}.{REPLICA_SET_NAME}-svc.{namespace}.svc.cluster.local:27017",
        directConnection=True,
        serverSelectionTimeoutMS=2000,
    )
    try:
        mongo_client.admin.command("ping")
        return True
    except PyMongoError:
        return False
    finally:
        mongo_client.close()


class RolloutSampler:
    """Samples pods and automation steps during a rollout and records the agent handshake per original pod UID."""

    def __init__(self, replica_set: MongoDB, previous_uids: dict):
        self.replica_set = replica_set
        self.previous_uids = previous_uids
        self.max_unavailable = 0
        self.observed_steps = {pod_name: set() for pod_name in previous_uids}
        self.waiting_since = {}
        self.violations = []

    def sample(self):
        pods = read_member_pods(self.replica_set)
        self.max_unavailable = max(self.max_unavailable, count_unavailable_members(pods, self.previous_uids))
        steps = read_automation_steps(self.replica_set)
        now = time.monotonic()
        for pod_name, pod in pods.items():
            if pod is None or pod.metadata.uid != self.previous_uids[pod_name]:
                continue
            step = steps.get(pod_name)
            if step in (STOP_FOR_NODE_REPLACEMENT_STEP, WAIT_NODE_REPLACEMENT_STEP):
                self.observed_steps[pod_name].add(step)
            if step != WAIT_NODE_REPLACEMENT_STEP:
                self.waiting_since.pop(pod_name, None)
                continue
            self.waiting_since.setdefault(pod_name, now)
            if mongod_accepts_connections(self.replica_set.namespace, pod_name):
                self.violations.append(
                    f"pod {pod_name} is waiting for node replacement but its mongod accepts connections"
                )
            if now - self.waiting_since[pod_name] > WAIT_NOT_READY_AFTER_SECONDS and pod_is_ready(pod):
                self.violations.append(
                    f"pod {pod_name} has been waiting for node replacement for over {WAIT_NOT_READY_AFTER_SECONDS} s "
                    "but is Ready"
                )


def read_rollout_baseline(replica_set: MongoDB) -> dict:
    """Captures the StatefulSet revision, member pod UIDs, primary and term before a template change."""
    status = read_replica_set_status(replica_set)
    return {
        "revision": replica_set.read_statefulset().status.update_revision,
        "uids": {pod_name: pod.metadata.uid for pod_name, pod in read_member_pods(replica_set).items()},
        "primary": primary_pod_name(status),
        "term": status["term"],
    }


def wait_for_rollout(replica_set: MongoDB, namespace: str, baseline: dict) -> RolloutSampler:
    """Waits until pods, StatefulSet and automation config all agree on a new revision, sampling the rollout."""
    # shortcut: 2 s sampling can miss a brief two-pod overlap; tighten once the operator exposes a rollout gauge.
    sampler = RolloutSampler(replica_set, baseline["uids"])

    # The rolling restart is done once pods, StatefulSet and automation config all agree on a new revision.
    def converged_on_new_revision():
        try:
            sampler.sample()
            revision = assert_infra_revisions_match(replica_set, namespace)
        except Exception as e:
            return False, str(e)
        return revision != baseline["revision"], f"revision is {revision}, previous was {baseline['revision']}"

    wait_until(
        converged_on_new_revision,
        timeout=1200,
        sleep_time=2,
        msg="infra revision to follow the template change",
    )
    return sampler


def assert_rollout_handshake(replica_set: MongoDB, namespace: str, baseline: dict, sampler: RolloutSampler):
    """Asserts the rollout replaced every member one at a time, primary last, with the agent handshake and at most
    one election."""
    assert sampler.max_unavailable <= 1, (
        f"{sampler.max_unavailable} members were unavailable at the same time during the rollout, "
        "the coordinator must replace one member at a time"
    )
    replica_set.assert_reaches_phase(Phase.Running, timeout=600, ignore_errors=True)

    revision = assert_infra_revisions_match(replica_set, namespace)
    assert revision != baseline["revision"], f"revision is still {revision!r}, the template change did not roll out"

    # A replacement always produces a new pod UID; only "differs" is observable from here.
    current_uids = {
        pod_name: pod.metadata.uid if pod else None for pod_name, pod in read_member_pods(replica_set).items()
    }
    unreplaced = [pod_name for pod_name, uid in baseline["uids"].items() if current_uids[pod_name] == uid]
    assert not unreplaced, f"member pods {unreplaced} were not replaced, uids {baseline['uids']} -> {current_uids}"
    assert not sampler.violations, "agent handshake violations during the rollout:\n" + "\n".join(sampler.violations)
    not_stopped_by_agent = [pod_name for pod_name in baseline["uids"] if not sampler.observed_steps[pod_name]]
    assert not not_stopped_by_agent, (
        f"member pods {not_stopped_by_agent} were replaced without the agent reporting "
        f"{STOP_FOR_NODE_REPLACEMENT_STEP} or {WAIT_NODE_REPLACEMENT_STEP} first, "
        f"observed steps {sampler.observed_steps}"
    )

    status_after = read_replica_set_status(replica_set)
    term_delta = status_after["term"] - baseline["term"]
    assert term_delta <= 1, (
        f"replica set term went from {baseline['term']} to {status_after['term']} during the rollout, "
        f"the coordinator must step the primary down at most once (primary was {baseline['primary']})"
    )

    creation_timestamps = {
        pod_name: pod.metadata.creation_timestamp for pod_name, pod in read_member_pods(replica_set).items()
    }
    members_created_after_primary = [
        pod_name
        for pod_name, created in creation_timestamps.items()
        if pod_name != baseline["primary"] and created >= creation_timestamps[baseline["primary"]]
    ]
    assert not members_created_after_primary, (
        f"primary pod {baseline['primary']} was not replaced last: {members_created_after_primary} were created at or "
        f"after it, creation timestamps {creation_timestamps}, primary term went from {baseline['term']} to "
        f"{status_after['term']}"
    )
