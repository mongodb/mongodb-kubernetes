from kubetester.kubetester import fcv_from_version
from kubetester.mongodb import MongoDB
from kubetester.mongotester import MongoDBBackgroundTester
from kubetester.opsmanager import MongoDBOpsManager
from kubetester.phase import Phase
from pytest import fixture, mark
from tests.opsmanager.static_ga_rollout import (
    ReplicaSetRolloutSampler,
    assert_custom_agent_url_configured,
    assert_on_delete_update_strategy,
    assert_replica_set_election_order,
    assert_rollout_handshake,
    build_ops_manager,
    build_static_ga_replica_set,
    read_replica_set_baseline,
    wait_for_execution_steps,
    wait_for_rollout,
)

TEST_DATA = {"foo": "bar"}
TEST_DB = "testdb"
TEST_COLLECTION = "testcollection"


@fixture(scope="module")
def ops_manager(namespace: str, custom_appdb_version: str) -> MongoDBOpsManager:
    return build_ops_manager(namespace, custom_appdb_version)


@fixture(scope="module", autouse=True)
def custom_agent_url_configured(namespace: str):
    assert_custom_agent_url_configured(namespace)


@fixture(scope="module")
def replica_set(ops_manager: MongoDBOpsManager, namespace: str, custom_mdb_prev_version: str) -> MongoDB:
    return build_static_ga_replica_set(ops_manager, namespace, custom_mdb_prev_version)


@fixture(scope="module")
def mdb_health_checker(replica_set: MongoDB) -> MongoDBBackgroundTester:
    return MongoDBBackgroundTester(replica_set.tester())


@mark.e2e_om_static_ga_version_change
def test_create_om(ops_manager: MongoDBOpsManager):
    ops_manager.update()
    ops_manager.om_status().assert_reaches_phase(Phase.Running, timeout=900)


@mark.e2e_om_static_ga_version_change
def test_replica_set_reaches_running_phase(replica_set: MongoDB, custom_mdb_prev_version: str):
    replica_set.update()
    wait_for_execution_steps(replica_set)
    replica_set.assert_reaches_phase(Phase.Running, timeout=600, ignore_errors=True)
    replica_set.tester().assert_version(custom_mdb_prev_version)


@mark.e2e_om_static_ga_version_change
def test_statefulset_uses_on_delete_update_strategy(replica_set: MongoDB):
    assert_on_delete_update_strategy(replica_set)


@mark.e2e_om_static_ga_version_change
def test_start_mongod_background_tester(mdb_health_checker: MongoDBBackgroundTester):
    mdb_health_checker.start()


@mark.e2e_om_static_ga_version_change
def test_insert_test_data(replica_set: MongoDB):
    replica_set.tester().client[TEST_DB][TEST_COLLECTION].insert_one(TEST_DATA)


@mark.e2e_om_static_ga_version_change
def test_mongodb_upgrade(replica_set: MongoDB, custom_mdb_version: str, custom_mdb_prev_version: str):
    baseline = read_replica_set_baseline(replica_set)

    replica_set.load()
    replica_set.set_version(custom_mdb_version)
    # Pins the FCV to the previous version so the downgrade below is allowed.
    replica_set["spec"]["featureCompatibilityVersion"] = fcv_from_version(custom_mdb_prev_version)
    replica_set.update()

    sampler = wait_for_rollout(ReplicaSetRolloutSampler(replica_set, baseline))
    assert_rollout_handshake(replica_set, baseline, sampler)
    assert_replica_set_election_order(replica_set, baseline)
    replica_set.tester().assert_version(custom_mdb_version)


@mark.e2e_om_static_ga_version_change
def test_mongodb_downgrade(replica_set: MongoDB, custom_mdb_prev_version: str):
    baseline = read_replica_set_baseline(replica_set)

    replica_set.load()
    replica_set.set_version(custom_mdb_prev_version)
    replica_set.update()

    sampler = wait_for_rollout(ReplicaSetRolloutSampler(replica_set, baseline))
    assert_rollout_handshake(replica_set, baseline, sampler)
    assert_replica_set_election_order(replica_set, baseline)
    replica_set.tester().assert_version(custom_mdb_prev_version)


@mark.e2e_om_static_ga_version_change
def test_mdb_healthy_throughout_version_change(mdb_health_checker: MongoDBBackgroundTester):
    mdb_health_checker.assert_healthiness()


@mark.e2e_om_static_ga_version_change
def test_data_exists(replica_set: MongoDB):
    assert replica_set.tester().client[TEST_DB][TEST_COLLECTION].estimated_document_count() == 1
