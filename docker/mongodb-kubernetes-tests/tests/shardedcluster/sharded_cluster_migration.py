import os

import pymongo
import pytest
from kubetester import try_load
from kubetester.kubetester import assert_statefulset_architecture, ensure_ent_version
from kubetester.kubetester import fixture as load_fixture
from kubetester.kubetester import get_migration_target_architecture, is_multi_cluster, run_periodically
from kubetester.mongodb import MongoDB
from kubetester.mongodb_proxy import query_proxy, wait_until
from kubetester.mongotester import MongoDBBackgroundTester, MongoTester
from kubetester.operator import Operator
from kubetester.phase import Phase
from pytest import fixture
from tests.shardedcluster.conftest import (
    enable_multi_cluster_deployment,
    get_member_cluster_clients_using_cluster_mapping,
    get_mongos_service_names,
)
from tests.vm_migration.vm_migration_common_helper import assert_migration_data_exists, insert_migration_data

MDB_RESOURCE_NAME = "sharded-cluster-migration"

skip_unless_static_ga = pytest.mark.skipif(
    os.getenv("MDB_STATIC_GA_INTERNAL", "false").lower() != "true",
    reason="Runs only where the operator selects static-ga",
)


def _new_cluster(namespace: str, version: str) -> MongoDB:
    existing = MongoDB.from_yaml(load_fixture("sharded-cluster.yaml"), namespace=namespace, name=MDB_RESOURCE_NAME)
    if try_load(existing):
        existing.delete()
        run_periodically(lambda: not try_load(existing), timeout=600, msg=f"{MDB_RESOURCE_NAME} to be deleted")

    resource = MongoDB.from_yaml(load_fixture("sharded-cluster.yaml"), namespace=namespace, name=MDB_RESOURCE_NAME)
    resource.set_version(ensure_ent_version(version))
    resource["metadata"].setdefault("annotations", {})["mongodb.com/v1.architecture"] = "static"
    if is_multi_cluster():
        enable_multi_cluster_deployment(resource)
    try_load(resource)
    return resource


def _tester(mdb: MongoDB) -> MongoTester:
    return mdb.tester(use_ssl=False, service_names=get_mongos_service_names(mdb))


def _statefulsets(mdb: MongoDB) -> list:
    statefulsets = []
    for cluster_member_client in get_member_cluster_clients_using_cluster_mapping(mdb.name, mdb.namespace):
        cluster_idx = cluster_member_client.cluster_index
        names = [mdb.shard_statefulset_name(shard_idx, cluster_idx) for shard_idx in range(mdb["spec"]["shardCount"])]
        names += [mdb.config_srv_statefulset_name(cluster_idx), mdb.mongos_statefulset_name(cluster_idx)]
        statefulsets += [cluster_member_client.read_namespaced_stateful_set(name, mdb.namespace) for name in names]
    return statefulsets


def _assert_proxies_serve_mongod(mdb: MongoDB, namespace: str) -> None:
    def all_running() -> bool:
        for cluster_member_client in get_member_cluster_clients_using_cluster_mapping(mdb.name, mdb.namespace):
            cluster_idx = cluster_member_client.cluster_index
            cluster_name = cluster_member_client.cluster_name
            pods = [
                mdb.shard_pod_name(shard_idx, member_idx, cluster_idx)
                for shard_idx in range(mdb["spec"]["shardCount"])
                for member_idx in range(mdb.shard_members_in_cluster(cluster_name))
            ]
            pods += [
                mdb.config_srv_pod_name(member_idx, cluster_idx)
                for member_idx in range(mdb.config_srv_members_in_cluster(cluster_name))
            ]
            for pod in pods:
                status = query_proxy(pod, namespace, api_client=cluster_member_client.api_client)
                if status["state"] != "running":
                    return False
        return True

    wait_until("every proxy to serve mongod", all_running)


@fixture(scope="module")
def mdb(namespace, custom_mdb_version: str):
    resource = MongoDB.from_yaml(
        load_fixture("sharded-cluster.yaml"),
        namespace=namespace,
        name=MDB_RESOURCE_NAME,
    )

    resource.set_version(ensure_ent_version(custom_mdb_version))
    resource.set_architecture_annotation()

    if is_multi_cluster():
        enable_multi_cluster_deployment(resource)

    try_load(resource)
    return resource


@fixture(scope="module")
def mongo_tester(mdb: MongoDB):
    service_names = get_mongos_service_names(mdb)
    return mdb.tester(use_ssl=False, service_names=service_names)


@fixture(scope="module")
def mdb_health_checker(mongo_tester: MongoTester) -> MongoDBBackgroundTester:
    # Architecture migration (static ↔ non-static) requires restarting many components, which can cause
    # extended unavailability. This shouldn't happen after fixes in CLOUDP-286686 and CLOUDP-375105, but it happens
    # again please refer to those tickets for understanding of the issue.
    return MongoDBBackgroundTester(mongo_tester)


@pytest.mark.e2e_sharded_cluster_migration
class TestShardedClusterMigrationStatic:

    def test_install_operator(self, operator: Operator):
        operator.wait_for_operator_ready()

    def test_create_cluster(self, mdb: MongoDB):
        mdb.update()
        mdb.assert_reaches_phase(Phase.Running, timeout=1200)

    def test_start_health_checker(self, mdb_health_checker):
        mdb_health_checker.start()

    def test_migrate_architecture(self, mdb: MongoDB):
        target_architecture = get_migration_target_architecture()

        mdb.trigger_architecture_migration()

        mdb.load()
        assert mdb["metadata"]["annotations"]["mongodb.com/v1.architecture"] == target_architecture

        mdb.assert_abandons_phase(Phase.Running, timeout=200)
        mdb.assert_reaches_phase(Phase.Running, timeout=1600)

        # Read StatefulSet after successful reconciliation
        for cluster_member_client in get_member_cluster_clients_using_cluster_mapping(mdb.name, mdb.namespace):
            cluster_idx = cluster_member_client.cluster_index

            for shard_idx in range(mdb["spec"]["shardCount"]):
                shard_sts_name = mdb.shard_statefulset_name(shard_idx, cluster_idx)
                shard_sts = cluster_member_client.read_namespaced_stateful_set(shard_sts_name, mdb.namespace)

                assert_statefulset_architecture(shard_sts, target_architecture)

            mongos_sts_name = mdb.mongos_statefulset_name(cluster_idx)
            mongos_sts = cluster_member_client.read_namespaced_stateful_set(mongos_sts_name, mdb.namespace)
            assert_statefulset_architecture(mongos_sts, target_architecture)

            config_sts_name = mdb.config_srv_statefulset_name(cluster_idx)
            config_sts = cluster_member_client.read_namespaced_stateful_set(config_sts_name, mdb.namespace)
            assert_statefulset_architecture(config_sts, target_architecture)

    def test_mdb_healthy_throughout_change_version(self, mdb_health_checker):
        mdb_health_checker.assert_healthiness()
        mdb_health_checker.stop()


@fixture(scope="module")
def static_to_static_ga_mdb(namespace, custom_mdb_version: str, operator: Operator) -> MongoDB:
    operator.wait_for_operator_ready()
    return _new_cluster(namespace, custom_mdb_version)


@fixture(scope="module")
def static_to_static_ga_health_checker(static_to_static_ga_mdb: MongoDB) -> MongoDBBackgroundTester:
    return MongoDBBackgroundTester(_tester(static_to_static_ga_mdb))


@skip_unless_static_ga
@pytest.mark.e2e_sharded_cluster_migration
class TestShardedClusterMigrationStaticToStaticGA:
    def test_create_cluster(self, static_to_static_ga_mdb: MongoDB):
        static_to_static_ga_mdb.update()
        static_to_static_ga_mdb.assert_reaches_phase(Phase.Running, timeout=1200)

    def test_cluster_starts_on_legacy_static(self, static_to_static_ga_mdb: MongoDB):
        for statefulset in _statefulsets(static_to_static_ga_mdb):
            assert_statefulset_architecture(statefulset, "static")

    def test_write_migration_data(self, static_to_static_ga_mdb: MongoDB):
        insert_migration_data(_tester(static_to_static_ga_mdb))

    def test_start_health_checker(self, static_to_static_ga_health_checker: MongoDBBackgroundTester):
        static_to_static_ga_health_checker.start()

    def test_migrate_to_static_ga(self, static_to_static_ga_mdb: MongoDB):
        static_to_static_ga_mdb.trigger_architecture_migration("static-ga")
        static_to_static_ga_mdb.load()
        assert static_to_static_ga_mdb["metadata"]["annotations"]["mongodb.com/v1.architecture"] == "static-ga"
        static_to_static_ga_mdb.assert_abandons_phase(Phase.Running, timeout=200)
        static_to_static_ga_mdb.assert_reaches_phase(Phase.Running, timeout=1600)
        for statefulset in _statefulsets(static_to_static_ga_mdb):
            assert_statefulset_architecture(statefulset, "static-ga")

    def test_proxy_serves_the_mongod_processes(self, static_to_static_ga_mdb: MongoDB, namespace: str):
        _assert_proxies_serve_mongod(static_to_static_ga_mdb, namespace)

    def test_migration_data_survived(self, static_to_static_ga_mdb: MongoDB):
        assert_migration_data_exists(_tester(static_to_static_ga_mdb))

    def test_mdb_healthy_throughout_change_version(self, static_to_static_ga_health_checker: MongoDBBackgroundTester):
        static_to_static_ga_health_checker.assert_healthiness()
        static_to_static_ga_health_checker.stop()
