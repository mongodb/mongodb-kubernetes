from typing import Callable, Optional

import pymongo
from kubernetes import client
from kubetester import try_load, wait_until
from kubetester.kubetester import KubernetesTester, ensure_ent_version, fcv_from_version
from kubetester.kubetester import fixture as load_fixture
from kubetester.kubetester import is_static_ga
from kubetester.mongodb import MongoDB
from kubetester.mongotester import MongoDBBackgroundTester, MongoTester, build_mongodb_uri
from kubetester.operator import Operator
from kubetester.opsmanager import MongoDBOpsManager
from kubetester.phase import Phase
from pymongo.errors import OperationFailure, PyMongoError
from pytest import fail, fixture, mark
from tests.conftest import is_multi_cluster
from tests.opsmanager.static_ga_rollout import (
    CONTROLLER_REVISION_LABEL,
    RolloutSampler,
    assert_custom_agent_url_configured,
    assert_infra_revisions_match,
    assert_rollout_handshake,
    build_ops_manager,
    outdated_pods,
    processes_without_infra_revision,
    read_member_pods,
    read_rollout_baseline,
    read_update_revision,
    wait_for_execution_steps,
)
from tests.shardedcluster.conftest import (
    enable_multi_cluster_deployment,
    get_member_cluster_clients_using_cluster_mapping,
    get_mongos_service_names,
)

# ShutdownInProgress, answered by a mongos while it quiesces before it stops.
SHUTDOWN_IN_PROGRESS_CODE = 91
MONGOS_PORT = 27017
ROLLOUT_TIMEOUT = 2400
UPGRADE_TIER_ORDER = ["configSrv", "shard", "mongos"]
static_ga_only = mark.skipif(not is_static_ga(), reason="runs only in the static-ga run")


def statefulset_tiers(sc: MongoDB) -> dict[str, list[str]]:
    return {
        "configSrv": [sc.config_srv_statefulset_name()],
        "shard": [sc.shard_statefulset_name(idx) for idx in range(sc["spec"]["shardCount"])],
        "mongos": [sc.mongos_statefulset_name()],
    }


def all_statefulset_names(sc: MongoDB) -> list[str]:
    return [name for names in statefulset_tiers(sc).values() for name in names]


def mongos_hosts(sc: MongoDB) -> dict[str, str]:
    return {
        sc.mongos_pod_name(idx): f"{sc.mongos_hostname(idx)}:{MONGOS_PORT}" for idx in range(sc["spec"]["mongosCount"])
    }


def mongos_answers_shutdown(host: str) -> bool:
    mongo_client = pymongo.MongoClient(host, directConnection=True, serverSelectionTimeoutMS=2000)
    try:
        mongo_client.admin.command("ping")
        return False
    except OperationFailure as e:
        return e.code == SHUTDOWN_IN_PROGRESS_CODE
    except PyMongoError:
        return False
    finally:
        mongo_client.close()


def draining_shards(sc: MongoDB) -> list[str]:
    return [
        name for entry in sc.get_automation_config_tester().get_sharding_entries() for name in entry.get("draining", [])
    ]


class ShardedRolloutSampler(RolloutSampler):
    """Records which mongos answered ShutdownInProgress while its original pod was still running."""

    def __init__(self, sc: MongoDB, baseline: dict, unchanged_processes: Optional[list[dict]]):
        super().__init__(sc, baseline, unchanged_processes)
        self.hosts = mongos_hosts(sc)
        self.shutdown_seen = {pod_name: False for pod_name in self.hosts}

    def sample(self):
        super().sample()
        for pod_name, host in self.hosts.items():
            pod = self.current_pods[pod_name]
            if (
                pod is not None
                and pod.metadata.uid == self.baseline["uids"][pod_name]
                and mongos_answers_shutdown(host)
            ):
                self.shutdown_seen[pod_name] = True


def assert_tier_order(namespace: str, baseline: dict, tiers: list[list[str]]):
    """Asserts every pod replaced in a tier was created before any pod replaced in the next tier."""
    pods = read_member_pods(namespace, baseline["groups"])
    created_per_tier = [
        [
            pods[pod_name].metadata.creation_timestamp
            for statefulset_name in tier
            for pod_name in baseline["groups"][statefulset_name]
            if pods[pod_name].metadata.uid != baseline["uids"][pod_name]
        ]
        for tier in tiers
    ]
    for earlier, later in zip(created_per_tier, created_per_tier[1:]):
        assert max(earlier) < min(later), (
            f"a pod of a tier was replaced after the next tier had started: last replaced pod created at {max(earlier)}, "
            f"first pod of the next tier created at {min(later)}"
        )


def set_pod_template_label(sc: MongoDB, value: str):
    sc.load()
    for pod_spec in ("configSrvPodSpec", "shardPodSpec", "mongosPodSpec"):
        metadata = sc["spec"].setdefault(pod_spec, {}).setdefault("podTemplate", {}).setdefault("metadata", {})
        metadata.setdefault("labels", {})["rollout-test"] = value


def roll_out(sc: MongoDB, change: Callable[[], None], tier_order: list[str], unchanged_processes: bool = False):
    """Applies `change` and waits for Running. With static-ga, samples the rollout and asserts its tier order, handshake
    and mongos shutdown."""
    if not is_static_ga():
        change()
        sc.update()
        sc.assert_reaches_phase(Phase.Running, timeout=ROLLOUT_TIMEOUT)
        return

    tiers = statefulset_tiers(sc)
    baseline = read_rollout_baseline(sc.namespace, [name for names in tiers.values() for name in names])
    processes = processes_without_infra_revision(sc) if unchanged_processes else None
    sampler = ShardedRolloutSampler(sc, baseline, processes)
    sampler.start()
    try:
        change()
        sc.update()
        sc.assert_reaches_phase(Phase.Running, timeout=ROLLOUT_TIMEOUT)
    finally:
        sampler.stop()

    assert_rollout_handshake(sc, baseline, sampler)
    assert_tier_order(sc.namespace, baseline, [tiers[tier] for tier in tier_order])
    not_quiesced = [pod_name for pod_name, seen in sampler.shutdown_seen.items() if not seen]
    assert not not_quiesced, f"mongos pods {not_quiesced} were replaced without answering ShutdownInProgress first"


@fixture(scope="module")
def ops_manager(namespace: str, custom_appdb_version: str) -> MongoDBOpsManager:
    return build_ops_manager(namespace, custom_appdb_version)


@fixture(scope="module")
def sc(request, namespace: str, custom_mdb_prev_version: str) -> MongoDB:
    resource = MongoDB.from_yaml(load_fixture("sharded-cluster-downgrade.yaml"), namespace=namespace)

    resource.set_version(ensure_ent_version(custom_mdb_prev_version))
    resource.set_architecture_annotation()

    if is_multi_cluster():
        enable_multi_cluster_deployment(
            resource=resource,
            shard_members_array=[1, 1, 1],
            mongos_members_array=[1, 1, 1],
            configsrv_members_array=[1, 1, 1],
        )

    if is_static_ga():
        assert not is_multi_cluster(), "the static-ga sharded run is single-cluster, run it on the kind single cluster"
        resource.configure(request.getfixturevalue("ops_manager"), resource.name)

    try_load(resource)
    return resource


@fixture(scope="module")
def mongod_tester(sc: MongoDB) -> MongoTester:
    if is_static_ga():
        # Seeding every mongos Pod lets pymongo skip a quiescing one; the Service would keep routing to it.
        return MongoTester(build_mongodb_uri(list(mongos_hosts(sc).values())), use_ssl=False)

    service_names = get_mongos_service_names(sc)
    return sc.tester(service_names=service_names)


@fixture(scope="module")
def mdb_health_checker(mongod_tester: MongoTester) -> MongoDBBackgroundTester:
    # static-ga asserts that no check fails at all; the other runs tolerate one sequential failure.
    return MongoDBBackgroundTester(mongod_tester, allowed_sequential_failures=0 if is_static_ga() else 1)


@mark.e2e_sharded_cluster_upgrade_downgrade
@mark.e2e_om_static_ga_sharded_upgrade_downgrade
def test_install_operator(operator: Operator):
    operator.wait_for_operator_ready()


@mark.e2e_om_static_ga_sharded_upgrade_downgrade
@static_ga_only
def test_create_om(namespace: str, ops_manager: MongoDBOpsManager):
    assert_custom_agent_url_configured(namespace)
    ops_manager.update()
    ops_manager.om_status().assert_reaches_phase(Phase.Running, timeout=900)


@mark.e2e_sharded_cluster_upgrade_downgrade
@mark.e2e_om_static_ga_sharded_upgrade_downgrade
class TestShardedClusterUpgradeDowngradeCreate(KubernetesTester):

    def test_mdb_created(self, sc: MongoDB):
        sc.update()
        if is_static_ga():
            wait_for_execution_steps(sc)
        sc.assert_reaches_phase(Phase.Running, timeout=1000)

    def test_start_mongod_background_tester(self, mdb_health_checker):
        mdb_health_checker.start()

    def test_db_connectable(self, mongod_tester: MongoTester, custom_mdb_prev_version: str):
        mongod_tester.assert_connectivity()
        mongod_tester.assert_version(custom_mdb_prev_version)


@mark.e2e_sharded_cluster_upgrade_downgrade
@mark.e2e_om_static_ga_sharded_upgrade_downgrade
class TestShardedClusterUpgradeDowngradeUpdate:

    def test_mongodb_upgrade(self, sc: MongoDB, custom_mdb_version: str, custom_mdb_prev_version: str):
        def change():
            sc.set_version(custom_mdb_version)
            sc["spec"]["featureCompatibilityVersion"] = fcv_from_version(custom_mdb_prev_version)

        roll_out(sc, change, UPGRADE_TIER_ORDER)

    def test_db_connectable(self, mongod_tester: MongoTester, custom_mdb_version: str):
        mongod_tester.assert_connectivity()
        mongod_tester.assert_version(custom_mdb_version)


@mark.e2e_sharded_cluster_upgrade_downgrade
@mark.e2e_om_static_ga_sharded_upgrade_downgrade
class TestShardedClusterUpgradeDowngradeRevert:

    def test_mongodb_downgrade(self, sc: MongoDB, custom_mdb_prev_version: str):
        roll_out(sc, lambda: sc.set_version(custom_mdb_prev_version), list(reversed(UPGRADE_TIER_ORDER)))

    def test_db_connectable(self, mongod_tester: MongoTester, custom_mdb_prev_version):
        mongod_tester.assert_connectivity()
        mongod_tester.assert_version(custom_mdb_prev_version)


@mark.e2e_om_static_ga_sharded_upgrade_downgrade
@static_ga_only
def test_revision_only_template_change_rolls_out_in_tier_order(sc: MongoDB):
    roll_out(sc, lambda: set_pod_template_label(sc, "revision-only"), UPGRADE_TIER_ORDER, unchanged_processes=True)


@mark.e2e_om_static_ga_sharded_upgrade_downgrade
@static_ga_only
def test_mongos_pod_deleted_mid_rollout_comes_back_on_old_revision(sc: MongoDB):
    namespace = sc.namespace
    names = all_statefulset_names(sc)
    config_sts = sc.config_srv_statefulset_name()
    mongos_sts = sc.mongos_statefulset_name()
    mongos_pod = sc.mongos_pod_name(0)
    old_mongos_revision = read_update_revision(namespace, mongos_sts)

    set_pod_template_label(sc, "mid-rollout")
    sc.update()
    wait_until(
        lambda: bool(outdated_pods(namespace, [config_sts])),
        timeout=600,
        sleep_time=2,
        msg="config server pods to be outdated",
    )

    old_uid = client.CoreV1Api().read_namespaced_pod(mongos_pod, namespace).metadata.uid
    client.CoreV1Api().delete_namespaced_pod(mongos_pod, namespace)

    def recreated_on_old_revision():
        pod = read_member_pods(namespace, {mongos_sts: [mongos_pod]})[mongos_pod]
        if pod is None or pod.metadata.uid == old_uid:
            return False, f"pod {mongos_pod} is not recreated yet"
        revision = pod.metadata.labels.get(CONTROLLER_REVISION_LABEL)
        return revision == old_mongos_revision, f"pod {mongos_pod} was recreated on revision {revision}"

    wait_until(recreated_on_old_revision, timeout=600, sleep_time=2, msg="deleted mongos pod to be recreated")
    assert outdated_pods(
        namespace, [config_sts]
    ), "all config server pods were replaced before the mongos pod was recreated, the mid-rollout case was not exercised"

    sc.assert_reaches_phase(Phase.Running, timeout=ROLLOUT_TIMEOUT)
    assert not outdated_pods(namespace, names), "pods were not replaced on the new revision"
    assert_infra_revisions_match(sc, names)


@mark.e2e_om_static_ga_sharded_upgrade_downgrade
@static_ga_only
def test_shard_removal_held_until_rollout_done(sc: MongoDB):
    namespace = sc.namespace
    names = all_statefulset_names(sc)

    set_pod_template_label(sc, "shard-removal")
    sc.update()
    wait_until(lambda: bool(outdated_pods(namespace, names)), timeout=600, sleep_time=2, msg="pods to be outdated")

    sc.load()
    sc["spec"]["shardCount"] = 2
    sc.update()
    wait_until(
        lambda: "Holding the shard removal" in (sc.get_status_message() or ""),
        timeout=1200,
        sleep_time=5,
        msg="shard removal to be held",
    )

    def replaced_before_draining():
        outdated = outdated_pods(namespace, names)
        draining = draining_shards(sc)
        if outdated and draining:
            fail(f"shards {draining} are draining while pods {outdated} are still outdated")
        return not outdated, f"outdated pods: {outdated}"

    wait_until(replaced_before_draining, timeout=ROLLOUT_TIMEOUT, sleep_time=5, msg="pods to be replaced")

    sc.assert_reaches_phase(Phase.Running, timeout=ROLLOUT_TIMEOUT)
    assert not draining_shards(sc), "shards are still draining after the resource reached Running"
    sc.tester(service_names=get_mongos_service_names(sc)).assert_number_of_shards(2)


@mark.e2e_sharded_cluster_upgrade_downgrade
@mark.e2e_om_static_ga_sharded_upgrade_downgrade
def test_mdb_healthy_throughout_change_version(mdb_health_checker: MongoDBBackgroundTester):
    mdb_health_checker.assert_healthiness()
