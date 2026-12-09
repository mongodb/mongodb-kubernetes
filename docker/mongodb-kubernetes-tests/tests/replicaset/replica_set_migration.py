import pytest
from kubetester import try_load
from kubetester.kubetester import assert_statefulset_architecture, ensure_ent_version
from kubetester.kubetester import fixture as load_fixture
from kubetester.kubetester import get_default_architecture, get_migration_target_architecture, run_periodically
from kubetester.mongodb import MongoDB
from kubetester.mongodb_proxy import query_proxy, wait_until
from kubetester.mongotester import MongoDBBackgroundTester, MongoTester
from kubetester.phase import Phase
from pytest import fixture
from tests.vm_migration.vm_migration_common_helper import assert_migration_data_exists, insert_migration_data

MDB_RESOURCE_NAME = "replica-set-migration"

skip_unless_static_ga = pytest.mark.skipif(
    get_default_architecture() != "static-ga",
    reason="Runs only where the variant default architecture is static-ga",
)


def _new_cluster(namespace: str, version: str, architecture: str) -> MongoDB:
    existing = MongoDB.from_yaml(load_fixture("replica-set.yaml"), namespace=namespace, name=MDB_RESOURCE_NAME)
    if try_load(existing):
        existing.delete()
        run_periodically(lambda: not try_load(existing), timeout=600, msg=f"{MDB_RESOURCE_NAME} to be deleted")

    resource = MongoDB.from_yaml(load_fixture("replica-set.yaml"), namespace=namespace, name=MDB_RESOURCE_NAME)
    resource.set_version(ensure_ent_version(version))
    resource["metadata"].setdefault("annotations", {})["mongodb.com/v1.architecture"] = architecture
    try_load(resource)
    return resource


def _assert_proxies_serve_mongod(mdb: MongoDB, namespace: str) -> None:
    pods = [f"{mdb.name}-{member}" for member in range(mdb.get_members())]

    def all_running() -> bool:
        for pod in pods:
            status = query_proxy(pod, namespace)
            if status["state"] != "running" or status["role"] != "main":
                return False
        return True

    wait_until("every proxy to serve mongod", all_running)


@fixture(scope="module")
def mdb(namespace, custom_mdb_version: str):
    resource = MongoDB.from_yaml(
        load_fixture("replica-set.yaml"),
        namespace=namespace,
        name=MDB_RESOURCE_NAME,
    )

    resource.set_version(ensure_ent_version(custom_mdb_version))
    resource.set_architecture_annotation()

    try_load(resource)
    return resource


@fixture(scope="module")
def mongo_tester(mdb: MongoDB):
    return mdb.tester()


@fixture(scope="module")
def mdb_health_checker(mongo_tester: MongoTester) -> MongoDBBackgroundTester:
    return MongoDBBackgroundTester(mongo_tester)


@pytest.mark.e2e_replica_set_migration
class TestReplicaSetMigrationStatic:
    def test_create_cluster(self, mdb: MongoDB):
        mdb.update()
        mdb.assert_reaches_phase(Phase.Running)

    def test_write_migration_data(self, mdb: MongoDB):
        insert_migration_data(mdb.tester())

    def test_start_health_checker(self, mdb_health_checker):
        mdb_health_checker.start()

    def test_migrate_architecture(self, mdb: MongoDB):
        target_architecture = get_migration_target_architecture()

        mdb.trigger_architecture_migration()

        mdb.load()
        assert mdb["metadata"]["annotations"]["mongodb.com/v1.architecture"] == target_architecture

        mdb.assert_abandons_phase(Phase.Running, timeout=1000)
        mdb.assert_reaches_phase(Phase.Running, timeout=1000)

        sts = mdb.read_statefulset()
        assert_statefulset_architecture(sts, target_architecture)

    def test_migration_data_survived(self, mdb: MongoDB):
        assert_migration_data_exists(mdb.tester())

    def test_mdb_healthy_throughout_change_version(self, mdb_health_checker):
        mdb_health_checker.assert_healthiness()
        mdb_health_checker.stop()


@fixture(scope="module")
def static_to_static_ga_mdb(namespace, custom_mdb_version: str) -> MongoDB:
    return _new_cluster(namespace, custom_mdb_version, "static")


@fixture(scope="module")
def static_to_static_ga_health_checker(static_to_static_ga_mdb: MongoDB) -> MongoDBBackgroundTester:
    return MongoDBBackgroundTester(static_to_static_ga_mdb.tester())


@skip_unless_static_ga
@pytest.mark.e2e_replica_set_migration
class TestReplicaSetMigrationStaticToStaticGA:
    def test_create_cluster(self, static_to_static_ga_mdb: MongoDB):
        static_to_static_ga_mdb.update()
        static_to_static_ga_mdb.assert_reaches_phase(Phase.Running)

    def test_cluster_starts_on_legacy_static(self, static_to_static_ga_mdb: MongoDB):
        assert_statefulset_architecture(static_to_static_ga_mdb.read_statefulset(), "static")

    def test_write_migration_data(self, static_to_static_ga_mdb: MongoDB):
        insert_migration_data(static_to_static_ga_mdb.tester())

    def test_start_health_checker(self, static_to_static_ga_health_checker: MongoDBBackgroundTester):
        static_to_static_ga_health_checker.start()

    def test_migrate_to_static_ga(self, static_to_static_ga_mdb: MongoDB):
        static_to_static_ga_mdb.trigger_architecture_migration("static-ga")
        static_to_static_ga_mdb.load()
        assert static_to_static_ga_mdb["metadata"]["annotations"]["mongodb.com/v1.architecture"] == "static-ga"
        static_to_static_ga_mdb.assert_abandons_phase(Phase.Running, timeout=1000)
        static_to_static_ga_mdb.assert_reaches_phase(Phase.Running, timeout=1000)
        assert_statefulset_architecture(static_to_static_ga_mdb.read_statefulset(), "static-ga")

    def test_proxy_serves_the_process(self, static_to_static_ga_mdb: MongoDB, namespace: str):
        _assert_proxies_serve_mongod(static_to_static_ga_mdb, namespace)

    def test_migration_data_survived(self, static_to_static_ga_mdb: MongoDB):
        assert_migration_data_exists(static_to_static_ga_mdb.tester())

    def test_mdb_healthy_throughout_change_version(self, static_to_static_ga_health_checker: MongoDBBackgroundTester):
        static_to_static_ga_health_checker.assert_healthiness()
        static_to_static_ga_health_checker.stop()
