from kubernetes import client
from kubernetes.client.exceptions import ApiException
from kubetester import try_load
from kubetester.kubetester import ensure_nested_objects
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.kubetester import run_periodically
from kubetester.mongodb import MongoDB
from kubetester.mongodb_search import MongoDBSearch
from kubetester.mongodb_user import MongoDBUser
from kubetester.opsmanager import MongoDBOpsManager
from kubetester.phase import Phase
from pytest import fixture, mark
from tests import test_logger
from tests.common.search.metrics_forwarder_tap.contract import (
    IDLE_METRICS,
    INDEX_METRICS,
    TEXT_QUERY_METRICS,
    VECTOR_QUERY_METRICS,
    ExportLog,
    ForwarderTarget,
    assert_exports_stop,
    assert_only_exports_proxied,
    wait_for_counter_totals,
    wait_for_metrics,
    wait_for_reported_hosts,
    wait_for_steady_indexes,
)
from tests.common.search.metrics_forwarder_tap.tap import MetricsTap, apply_proxy_override, assert_forwarder_uses_proxy
from tests.common.search.metrics_forwarder_tap.workload import SearchWorkload
from tests.common.search.search_deployment_helper import SearchDeploymentHelper
from tests.common.search.search_resource_names import (
    metrics_forwarder_configmap_name,
    metrics_forwarder_deployment_name,
)
from tests.common.search.sharded_search_helper import (
    create_issuer_ca,
    create_lb_certificates,
    create_per_shard_search_tls_certs,
    get_search_tester,
)
from tests.conftest import get_default_operator
from tests.search.om_deployment import get_ops_manager

logger = test_logger.get_test_logger(__name__)

ADMIN_USER_NAME = "mdb-admin-user"
ADMIN_USER_PASSWORD = f"{ADMIN_USER_NAME}-password"

MONGOT_USER_NAME = "search-sync-source"
MONGOT_USER_PASSWORD = f"{MONGOT_USER_NAME}-password"

USER_NAME = "mdb-user"
USER_PASSWORD = f"{USER_NAME}-password"

MDB_RESOURCE_NAME = "mdb-sh"
MDBS_RESOURCE_NAME = MDB_RESOURCE_NAME

INITIAL_SHARD_COUNT = 2
SCALED_UP_SHARD_COUNT = 3
MONGODS_PER_SHARD = 1
MONGOS_COUNT = 1
CONFIG_SERVER_COUNT = 1

# The gRPC port reported to Ops Manager for every mongot host (MongotDefaultGrpcPort).
MONGOT_GRPC_PORT = 27028

MDBS_TLS_CERT_PREFIX = "certs"
CA_CONFIGMAP_NAME = f"{MDB_RESOURCE_NAME}-ca"


@fixture(scope="module")
def sharded_ca_configmap(issuer_ca_filepath: str, namespace: str) -> str:
    return create_issuer_ca(issuer_ca_filepath, namespace, CA_CONFIGMAP_NAME)


@fixture(scope="function")
def helper(namespace: str) -> SearchDeploymentHelper:
    # TLS certificates are provisioned up front for the maximum (scaled-up) shard count so that
    # adding a shard later requires no certificate bootstrap. The cluster still starts at
    # INITIAL_SHARD_COUNT shards (from the YAML fixture) and is scaled up at runtime.
    return SearchDeploymentHelper(
        namespace=namespace,
        mdb_resource_name=MDB_RESOURCE_NAME,
        mdbs_resource_name=MDBS_RESOURCE_NAME,
        shard_count=SCALED_UP_SHARD_COUNT,
        mongods_per_shard=MONGODS_PER_SHARD,
        mongos_count=MONGOS_COUNT,
        config_server_count=CONFIG_SERVER_COUNT,
        tls_cert_prefix=MDBS_TLS_CERT_PREFIX,
        ca_configmap_name=CA_CONFIGMAP_NAME,
    )


@fixture(scope="function")
def om(namespace: str) -> MongoDBOpsManager:
    ops_manager = get_ops_manager(namespace)
    assert ops_manager is not None
    return ops_manager


@fixture(scope="function")
def mdb(namespace: str, sharded_ca_configmap: str, helper: SearchDeploymentHelper) -> MongoDB:
    return helper.create_sharded_mdb(set_tls_ca=True)


@fixture(scope="function")
def mdbs(namespace: str) -> MongoDBSearch:
    resource = MongoDBSearch.from_yaml(
        yaml_fixture("search-sharded-managed-lb.yaml"),
        namespace=namespace,
        name=MDBS_RESOURCE_NAME,
    )
    if try_load(resource):
        return resource
    resource["spec"]["source"]["mongodbResourceRef"]["name"] = MDB_RESOURCE_NAME
    resource["spec"]["clusters"][0]["replicas"] = 1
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


@fixture(scope="function")
def metrics_tap(namespace: str, om: MongoDBOpsManager) -> MetricsTap:
    return MetricsTap(namespace, om.om_status().get_url())


def forwarder_target(om: MongoDBOpsManager, mdbs: MongoDBSearch) -> ForwarderTarget:
    project_id = om.get_om_tester(project_name=MDB_RESOURCE_NAME).context.project_id
    return ForwarderTarget.of(mdbs, project_id, sharded=True)


def mongot_hostnames(mdbs: MongoDBSearch, shard_count: int) -> set[str]:
    return mdbs.shard_mongot_pod_hostnames([f"{mdbs.name}-{i}" for i in range(shard_count)])


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_install_operator(namespace: str, operator_installation_config: dict[str, str]):
    operator = get_default_operator(namespace, operator_installation_config=operator_installation_config)
    operator.wait_for_operator_ready()


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_create_ops_manager(om: MongoDBOpsManager):
    om.update()
    om.om_status().assert_reaches_phase(Phase.Running, timeout=1200)
    om.appdb_status().assert_reaches_phase(Phase.Running, timeout=600)


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_deploy_metrics_tap(metrics_tap: MetricsTap):
    metrics_tap.deploy()


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_install_tls_certificates(helper: SearchDeploymentHelper, mdb: MongoDB, issuer: str):
    # Creates MongoDB server certs for every shard up to the helper's shard_count
    # (SCALED_UP_SHARD_COUNT), so the shard added later already has its certificate.
    helper.install_sharded_tls_certificates()


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_create_database_resource(mdb: MongoDB):
    mdb.update()
    mdb.assert_reaches_phase(Phase.Running, timeout=900)


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_create_users(
    helper: SearchDeploymentHelper, admin_user: MongoDBUser, user: MongoDBUser, mongot_user: MongoDBUser
):
    helper.deploy_users(
        admin_user,
        ADMIN_USER_PASSWORD,
        user,
        USER_PASSWORD,
        mongot_user,
        MONGOT_USER_PASSWORD,
    )


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_deploy_lb_certificates(namespace: str, issuer: str):
    # SANs cover every shard's proxy service up to SCALED_UP_SHARD_COUNT so the managed-LB
    # certificate does not need to be recreated when a shard is added.
    create_lb_certificates(
        namespace, issuer, SCALED_UP_SHARD_COUNT, MDB_RESOURCE_NAME, MDBS_RESOURCE_NAME, MDBS_TLS_CERT_PREFIX
    )


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_create_search_tls_certificate(namespace: str, issuer: str):
    # Per-shard search certs are created for every shard up to SCALED_UP_SHARD_COUNT so the
    # shard added later already has its certificate.
    create_per_shard_search_tls_certs(
        namespace, issuer, MDBS_TLS_CERT_PREFIX, SCALED_UP_SHARD_COUNT, MDB_RESOURCE_NAME, MDBS_RESOURCE_NAME
    )


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_create_search_resource(mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    apply_proxy_override(mdbs, metrics_tap.proxy_url)
    mdbs.update()
    mdbs.assert_reaches_phase(Phase.Running, timeout=600)


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_metrics_forwarder_status(om: MongoDBOpsManager, mdbs: MongoDBSearch):
    def check_metrics_forwarder_status():
        mdbs.reload()
        status = mdbs.get_metrics_forwarder_status()
        return status is not None and status.get("phase") == Phase.Running.name

    run_periodically(check_metrics_forwarder_status, timeout=180, interval=10)

    tester = om.get_om_tester(MDB_RESOURCE_NAME)
    tester.assert_mongot_hosts_converged(mongot_hostnames(mdbs, INITIAL_SHARD_COUNT))


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_forwarder_exports_through_tap(om: MongoDBOpsManager, mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    assert_forwarder_uses_proxy(
        mdbs.namespace, metrics_forwarder_deployment_name(MDBS_RESOURCE_NAME), metrics_tap.proxy_url
    )
    log = ExportLog(metrics_tap, from_start=True)
    wait_for_metrics(log, forwarder_target(om, mdbs), mongot_hostnames(mdbs, INITIAL_SHARD_COUNT), IDLE_METRICS)
    assert_only_exports_proxied(metrics_tap)


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_search_workload_metrics(om: MongoDBOpsManager, mdb: MongoDB, mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    # The collection is distributed over all shards so that every shard's mongot answers queries.
    workload = SearchWorkload(
        get_search_tester(mdb, ADMIN_USER_NAME, ADMIN_USER_PASSWORD, use_ssl=True), shard_collection=True
    )
    workload.prepare()

    target = forwarder_target(om, mdbs)
    hostnames = mongot_hostnames(mdbs, INITIAL_SHARD_COUNT)
    log = ExportLog(metrics_tap)
    # latency.avg is only exported for scrape intervals in which mongot answered queries, so
    # the workload keeps querying until every metric has shown up.
    wait_for_metrics(
        log,
        target,
        hostnames,
        INDEX_METRICS | TEXT_QUERY_METRICS | VECTOR_QUERY_METRICS,
        timeout=900,
        on_tick=workload.run_queries,
    )
    wait_for_steady_indexes(log, target, hostnames)
    # mongos may reject an invalid query before any mongot sees it, so only the queries every
    # shard answers are counted.
    wait_for_counter_totals(log, target, hostnames, workload.minimum_counter_totals(include_rejected=False))


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_scaling_shard_mongots_updates_hosts(om: MongoDBOpsManager, mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    """Scaling a shard's mongot count up/down registers/deregisters one host per mongot pod per shard."""
    tester = om.get_om_tester(MDB_RESOURCE_NAME)

    mdbs["spec"]["clusters"][0]["replicas"] = 2
    mdbs.update()
    mdbs.assert_reaches_phase(Phase.Running, timeout=600)
    tester.assert_mongot_hosts_converged(mongot_hostnames(mdbs, INITIAL_SHARD_COUNT))
    wait_for_reported_hosts(metrics_tap, forwarder_target(om, mdbs), mongot_hostnames(mdbs, INITIAL_SHARD_COUNT))

    mdbs["spec"]["clusters"][0]["replicas"] = 1
    mdbs.update()
    mdbs.assert_reaches_phase(Phase.Running, timeout=600)
    tester.assert_mongot_hosts_converged(mongot_hostnames(mdbs, INITIAL_SHARD_COUNT))
    wait_for_reported_hosts(metrics_tap, forwarder_target(om, mdbs), mongot_hostnames(mdbs, INITIAL_SHARD_COUNT))


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_adding_shard_updates_hosts(om: MongoDBOpsManager, mdb: MongoDB, mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    """Adding a shard registers a MONGOT host for the new shard's mongot pod(s).

    All TLS certificates for the scaled-up shard count were provisioned during setup, so this
    only needs to bump the shard count.
    """
    mdb.load()
    mdb["spec"]["shardCount"] = SCALED_UP_SHARD_COUNT
    mdb.update()
    mdb.assert_reaches_phase(Phase.Running, timeout=900)

    mdbs.assert_reaches_phase(Phase.Running, timeout=600)
    tester = om.get_om_tester(MDB_RESOURCE_NAME)
    tester.assert_mongot_hosts_converged(mongot_hostnames(mdbs, SCALED_UP_SHARD_COUNT))
    wait_for_reported_hosts(metrics_tap, forwarder_target(om, mdbs), mongot_hostnames(mdbs, SCALED_UP_SHARD_COUNT))


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_removing_shard_updates_hosts(
    om: MongoDBOpsManager, mdb: MongoDB, mdbs: MongoDBSearch, metrics_tap: MetricsTap
):
    """Removing a shard deregisters the MONGOT host(s) of the removed shard."""
    mdb.load()
    mdb["spec"]["shardCount"] = INITIAL_SHARD_COUNT
    mdb.update()
    mdb.assert_reaches_phase(Phase.Running, timeout=1200)

    mdbs.assert_reaches_phase(Phase.Running, timeout=600)
    tester = om.get_om_tester(MDB_RESOURCE_NAME)
    tester.assert_mongot_hosts_converged(mongot_hostnames(mdbs, INITIAL_SHARD_COUNT))
    wait_for_reported_hosts(metrics_tap, forwarder_target(om, mdbs), mongot_hostnames(mdbs, INITIAL_SHARD_COUNT))


@mark.e2e_search_enterprise_metrics_forwarder_sharded
def test_disable_metrics_forwarder(mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    """Disable the metrics forwarder and verify cleanup."""
    ensure_nested_objects(mdbs, ["spec", "observability", "metricsForwarder"])
    mdbs["spec"]["observability"]["metricsForwarder"]["mode"] = "disabled"
    mdbs.update()

    def check_metrics_forwarder_status():
        mdbs.reload()
        status = mdbs.get_metrics_forwarder_status()
        return status is not None and status.get("phase") == Phase.Disabled.name

    run_periodically(check_metrics_forwarder_status, timeout=120, interval=10)

    def check_deployment_deleted():
        try:
            client.AppsV1Api().read_namespaced_deployment(
                metrics_forwarder_deployment_name(MDBS_RESOURCE_NAME), mdbs.namespace
            )
            return False
        except ApiException as e:
            return e.status == 404

    run_periodically(check_deployment_deleted, timeout=60, interval=5)
    assert_exports_stop(metrics_tap, mdbs.namespace, metrics_forwarder_deployment_name(MDBS_RESOURCE_NAME))

    def check_configmap_deleted():
        try:
            client.CoreV1Api().read_namespaced_config_map(
                metrics_forwarder_configmap_name(MDBS_RESOURCE_NAME), mdbs.namespace
            )
            return False
        except ApiException as e:
            return e.status == 404

    run_periodically(check_configmap_deleted, timeout=60, interval=5)
