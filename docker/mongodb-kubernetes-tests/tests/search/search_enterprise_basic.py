import yaml
from kubetester import get_statefulset, try_load, wait_for_statefulset_ready
from kubetester.kubetester import KubernetesTester
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.mongodb import MongoDB
from kubetester.mongodb_search import MongoDBSearch
from kubetester.mongodb_user import MongoDBUser
from kubetester.omtester import skip_if_cloud_manager
from kubetester.operator import Operator
from kubetester.phase import Phase
from pytest import fixture, mark
from tests import test_logger
from tests.common.mongodb_tools_pod import mongodb_tools_pod
from tests.common.search import movies_search_helper
from tests.common.search.movies_search_helper import SampleMoviesSearchHelper
from tests.common.search.search_deployment_helper import SearchDeploymentHelper
from tests.common.search.search_resource_names import mongot_statefulset_name
from tests.common.search.search_tester import SearchTester
from tests.conftest import local_operator, register_own_cluster, wait_for_registered_member_clusters
from tests.search.om_deployment import get_ops_manager

logger = test_logger.get_test_logger(__name__)

ADMIN_USER_NAME = "mdb-admin-user"
ADMIN_USER_PASSWORD = f"{ADMIN_USER_NAME}-password"

MONGOT_USER_NAME = "search-sync-source"
MONGOT_USER_PASSWORD = f"{MONGOT_USER_NAME}-password"

USER_NAME = "mdb-user"
USER_PASSWORD = f"{USER_NAME}-password"

MDB_RESOURCE_NAME = "mdb-rs"


@fixture(scope="function")
def helper(namespace: str) -> SearchDeploymentHelper:
    return SearchDeploymentHelper(
        namespace=namespace,
        mdb_resource_name=MDB_RESOURCE_NAME,
        mdbs_resource_name=MDB_RESOURCE_NAME,
    )


@fixture(scope="function")
def mdb(namespace: str) -> MongoDB:
    resource = MongoDB.from_yaml(
        yaml_fixture("enterprise-replicaset-sample-mflix.yaml"),
        name=MDB_RESOURCE_NAME,
        namespace=namespace,
    )
    resource.configure(om=get_ops_manager(namespace), project_name=MDB_RESOURCE_NAME)
    try_load(resource)
    return resource


@fixture(scope="function")
def mdbs(namespace: str) -> MongoDBSearch:
    resource = MongoDBSearch.from_yaml(yaml_fixture("search-minimal.yaml"), namespace=namespace, name=MDB_RESOURCE_NAME)
    try_load(resource)
    return resource


@fixture(scope="function")
def admin_user(helper: SearchDeploymentHelper) -> MongoDBUser:
    return helper.admin_user_resource(ADMIN_USER_NAME)


@fixture(scope="function")
def user(helper: SearchDeploymentHelper) -> MongoDBUser:
    return helper.user_resource(USER_NAME)


@fixture(scope="function")
def mongot_user(helper: SearchDeploymentHelper, mdbs: MongoDBSearch) -> MongoDBUser:
    return helper.mongot_user_resource(mdbs.name, MONGOT_USER_NAME)


@mark.e2e_search_enterprise_basic
def test_install_operator(default_operator: Operator):
    default_operator.wait_for_operator_ready()


@mark.e2e_search_enterprise_basic
@skip_if_cloud_manager
def test_create_ops_manager(namespace: str):
    ops_manager = get_ops_manager(namespace)
    assert ops_manager is not None
    ops_manager.update()
    ops_manager.om_status().assert_reaches_phase(Phase.Running, timeout=1200)
    ops_manager.appdb_status().assert_reaches_phase(Phase.Running, timeout=600)


@mark.e2e_search_enterprise_basic
def test_create_database_resource(mdb: MongoDB):
    mdb.update()
    mdb.assert_reaches_phase(Phase.Running, timeout=600)


@mark.e2e_search_enterprise_basic
def test_create_users(
    helper: SearchDeploymentHelper, admin_user: MongoDBUser, user: MongoDBUser, mongot_user: MongoDBUser, mdb: MongoDB
):
    helper.deploy_users(
        admin_user,
        ADMIN_USER_PASSWORD,
        user,
        USER_PASSWORD,
        mongot_user,
        MONGOT_USER_PASSWORD,
    )


@mark.e2e_search_enterprise_basic
def test_create_search_resource(mdbs: MongoDBSearch):
    mdbs.update()
    mdbs.assert_reaches_phase(Phase.Running, timeout=300)


@mark.e2e_search_enterprise_basic
def test_wait_for_database_resource_ready(mdb: MongoDB):
    # The mongot wiring is applied as an in-memory automation-config override and does not bump
    # the MongoDB generation, so there is no phase/generation transition to wait on; poll the
    # mongods for the search parameters directly.
    def mongot_params_wired(m: MongoDB) -> bool:
        if m.get_status_phase() != Phase.Running:
            return False
        for idx in range(m.get_members()):
            mongod_config = yaml.safe_load(
                KubernetesTester.run_command_in_pod_container(
                    f"{m.name}-{idx}", m.namespace, ["cat", "/data/automation-mongod.conf"]
                )
            )
            set_parameter = mongod_config.get("setParameter", {})
            if "mongotHost" not in set_parameter or "searchIndexManagementHostAndPort" not in set_parameter:
                return False
        return True

    mdb.wait_for(mongot_params_wired, timeout=600, should_raise=True)


@fixture(scope="function")
def sample_movies_helper(mdb: MongoDB, namespace: str) -> SampleMoviesSearchHelper:
    return movies_search_helper.SampleMoviesSearchHelper(
        SearchTester.for_replicaset(mdb, USER_NAME, USER_PASSWORD),
        tools_pod=mongodb_tools_pod.get_tools_pod(namespace, mdb.get_version()),
    )


@mark.e2e_search_enterprise_basic
def test_search_restore_sample_database(sample_movies_helper: SampleMoviesSearchHelper):
    sample_movies_helper.restore_sample_database()


@mark.e2e_search_enterprise_basic
def test_search_create_search_index(sample_movies_helper: SampleMoviesSearchHelper):
    sample_movies_helper.create_search_index()


@mark.e2e_search_enterprise_basic
def test_search_assert_search_query(sample_movies_helper: SampleMoviesSearchHelper):
    sample_movies_helper.assert_search_query(retry_timeout=60)


@mark.e2e_search_enterprise_basic
@mark.skipif(local_operator(), reason="Self-registration requires a Kubernetes-managed operator pod")
def test_search_reconciles_after_own_cluster_registration(
    namespace: str, default_operator: Operator, mdbs: MongoDBSearch, sample_movies_helper: SampleMoviesSearchHelper
):
    clusters = mdbs["spec"]["clusters"]
    assert (
        len(clusters) == 1 and "name" not in clusters[0] and "index" not in clusters[0]
    ), f"This test requires a fixture with one unnamed, unindexed Search cluster entry: {clusters}"

    sts_name = mongot_statefulset_name(mdbs.name)
    original_uid = get_statefulset(namespace, sts_name).metadata.uid
    own_cluster = register_own_cluster(default_operator)
    wait_for_registered_member_clusters(namespace, {own_cluster}, api_client=default_operator.api_client)

    mdbs.load()
    cpu_request = "1500m"
    mdbs["spec"]["clusters"][0]["resourceRequirements"] = {"requests": {"cpu": cpu_request}}
    mdbs.update()
    mdbs.assert_reaches_phase(Phase.Running, timeout=300)
    wait_for_statefulset_ready(namespace, sts_name)
    sts = get_statefulset(namespace, sts_name)
    assert sts.metadata.uid == original_uid, "Day 2 setup must not recreate the mongot StatefulSet"
    mongot = next(c for c in sts.spec.template.spec.containers if c.name == "mongot")
    assert mongot.resources.requests["cpu"] == cpu_request
    sample_movies_helper.assert_search_query(retry_timeout=60)
