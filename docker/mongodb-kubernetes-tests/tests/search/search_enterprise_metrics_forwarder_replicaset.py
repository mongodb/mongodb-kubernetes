from kubernetes import client
from kubernetes.client.exceptions import ApiException
from kubetester import try_load
from kubetester.kubetester import KubernetesTester, ensure_nested_objects
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.kubetester import run_periodically
from kubetester.mongodb import MongoDB
from kubetester.mongodb_search import MongoDBSearch
from kubetester.mongodb_user import MongoDBUser
from kubetester.opsmanager import MongoDBOpsManager
from kubetester.phase import Phase
from pytest import fixture, mark
from tests import test_logger
from tests.common.search.connectivity import (
    wait_for_metrics_forwarder_phase,
    wait_for_resource_deleted,
    wait_for_search_deleted,
)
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
    wait_for_restart_count,
    wait_for_steady_indexes,
)
from tests.common.search.metrics_forwarder_tap.tap import MetricsTap, apply_proxy_override, assert_forwarder_uses_proxy
from tests.common.search.metrics_forwarder_tap.workload import SearchWorkload
from tests.common.search.replicaset_search_helper import verify_rs_mongod_parameters
from tests.common.search.search_deployment_helper import SearchDeploymentHelper
from tests.common.search.search_resource_names import (
    metrics_forwarder_agent_key_secret_name,
    metrics_forwarder_ca_configmap_name,
    metrics_forwarder_configmap_name,
    metrics_forwarder_deployment_name,
    metrics_forwarder_state_configmap_name,
)
from tests.common.search.search_tester import SearchTester
from tests.conftest import get_default_operator
from tests.constants import METRICS_FORWARDER_SA_NAME
from tests.search.om_deployment import get_ops_manager

logger = test_logger.get_test_logger(__name__)

ADMIN_USER_NAME = "mdb-admin-user"
ADMIN_USER_PASSWORD = f"{ADMIN_USER_NAME}-password"

MONGOT_USER_NAME = "search-sync-source"
MONGOT_USER_PASSWORD = f"{MONGOT_USER_NAME}-password"

USER_NAME = "mdb-user"
USER_PASSWORD = f"{USER_NAME}-password"

MDB_RESOURCE_NAME = "mdb-rs"

# Finalizer the metrics forwarder controller holds on the MongoDBSearch: it must survive a
# forwarder disable (only CR deletion releases it, after Ops Manager host deregistration).
METRICS_FORWARDER_FINALIZER = "mongodb.com/v1.searchMongotHostsRemovalFinalizer"

# setParameter keys the search controller injects into the source's automation config
# (controllers/searchcontroller buildSearchSetParameters); all must drop after CR delete.
SEARCH_SET_PARAMETER_KEYS = (
    "mongotHost",
    "searchIndexManagementHostAndPort",
    "skipAuthenticationToSearchIndexManagementServer",
    "skipAuthenticationToMongot",
    "searchTLSMode",
    "useGrpcForSearch",
)


@fixture(scope="function")
def helper(namespace: str) -> SearchDeploymentHelper:
    return SearchDeploymentHelper(
        namespace=namespace,
        mdb_resource_name=MDB_RESOURCE_NAME,
        mdbs_resource_name=MDB_RESOURCE_NAME,
    )


@fixture(scope="function")
def om(namespace: str) -> MongoDBOpsManager:
    ops_manager = get_ops_manager(namespace)
    assert ops_manager is not None
    return ops_manager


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
    ensure_nested_objects(resource["spec"]["clusters"][0], ["loadBalancer", "managed"])
    resource["spec"]["clusters"][0]["replicas"] = 1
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


@fixture(scope="function")
def metrics_tap(namespace: str, om: MongoDBOpsManager) -> MetricsTap:
    return MetricsTap(namespace, om.om_status().get_url())


def forwarder_target(om: MongoDBOpsManager, mdbs: MongoDBSearch) -> ForwarderTarget:
    project_id = om.get_om_tester(project_name=MDB_RESOURCE_NAME).context.project_id
    return ForwarderTarget.of(mdbs, project_id, sharded=False)


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_install_operator(namespace: str, operator_installation_config: dict[str, str]):
    operator = get_default_operator(namespace, operator_installation_config=operator_installation_config)
    operator.wait_for_operator_ready()


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_create_ops_manager(om: MongoDBOpsManager):
    om.update()
    om.om_status().assert_reaches_phase(Phase.Running, timeout=1200)
    om.appdb_status().assert_reaches_phase(Phase.Running, timeout=600)


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_deploy_metrics_tap(metrics_tap: MetricsTap):
    metrics_tap.deploy()


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_create_database_resource(mdb: MongoDB):
    mdb.update()
    mdb.assert_reaches_phase(Phase.Running, timeout=300)


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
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


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_create_search_resource(mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    apply_proxy_override(mdbs, metrics_tap.proxy_url)
    mdbs.update()
    mdbs.assert_reaches_phase(Phase.Running, timeout=300)


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_metrics_forwarder_status(om: MongoDBOpsManager, mdbs: MongoDBSearch):
    wait_for_metrics_forwarder_phase(mdbs, Phase.Running)

    # Per-cluster surface: single-cluster + managed LB + metrics forwarder enabled, so the
    # one status.clusters entry must report search, loadBalancer AND metricsForwarder Running.
    mdbs.assert_cluster_statuses(expected_count=1, expect_managed_lb=True, expect_metrics_forwarder=True)

    tester = om.get_om_tester(project_name=MDB_RESOURCE_NAME)
    tester.assert_mongot_hosts_converged(mdbs.mongot_pod_hostnames())


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_forwarder_exports_through_tap(om: MongoDBOpsManager, mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    assert_forwarder_uses_proxy(
        mdbs.namespace, metrics_forwarder_deployment_name(MDB_RESOURCE_NAME), metrics_tap.proxy_url
    )
    log = ExportLog(metrics_tap, from_start=True)
    wait_for_metrics(log, forwarder_target(om, mdbs), mdbs.mongot_pod_hostnames(), IDLE_METRICS)
    assert_only_exports_proxied(metrics_tap)


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_search_workload_metrics(om: MongoDBOpsManager, mdb: MongoDB, mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    # Idle metrics can arrive before the automation agents have configured mongod for Search.
    verify_rs_mongod_parameters(mdb.namespace, mdb.name, mdb.get_members(), expected_host=None)
    workload = SearchWorkload(SearchTester.for_replicaset(mdb, ADMIN_USER_NAME, ADMIN_USER_PASSWORD))
    workload.prepare()

    target = forwarder_target(om, mdbs)
    hostnames = mdbs.mongot_pod_hostnames()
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
    wait_for_counter_totals(log, target, hostnames, workload.minimum_counter_totals(include_rejected=True))


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_scaling_updates_hosts(om: MongoDBOpsManager, mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    tester = om.get_om_tester(project_name=MDB_RESOURCE_NAME)

    mdbs["spec"]["clusters"][0]["replicas"] = 3
    mdbs.update()
    mdbs.assert_reaches_phase(Phase.Running, timeout=300)
    tester.assert_mongot_hosts_converged(mdbs.mongot_pod_hostnames())
    wait_for_reported_hosts(metrics_tap, forwarder_target(om, mdbs), mdbs.mongot_pod_hostnames())

    mdbs["spec"]["clusters"][0]["replicas"] = 2
    mdbs.update()
    mdbs.assert_reaches_phase(Phase.Running, timeout=300)
    tester.assert_mongot_hosts_converged(mdbs.mongot_pod_hostnames())
    wait_for_reported_hosts(metrics_tap, forwarder_target(om, mdbs), mdbs.mongot_pod_hostnames())


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_mongot_restart_is_observed_by_forwarder(
    om: MongoDBOpsManager, mdbs: MongoDBSearch, namespace: str, metrics_tap: MetricsTap
):
    core_v1 = client.CoreV1Api()
    deployment = client.AppsV1Api().read_namespaced_deployment(
        metrics_forwarder_deployment_name(MDB_RESOURCE_NAME), namespace
    )
    assert deployment.spec.template.spec.service_account_name == METRICS_FORWARDER_SA_NAME

    pod_name = f"{MDB_RESOURCE_NAME}-search-0-0"

    def mongot_restart_count() -> int:
        pod = core_v1.read_namespaced_pod(pod_name, namespace)
        return next(cs.restart_count for cs in pod.status.container_statuses if cs.name == "mongot")

    restarts_before = mongot_restart_count()
    KubernetesTester.run_command_in_pod_container(pod_name, namespace, ["sh", "-c", "kill -TERM 1"], container="mongot")
    run_periodically(
        lambda: mongot_restart_count() > restarts_before,
        timeout=180,
        sleep_time=5,
        msg="mongot container restart",
    )
    mdbs.assert_reaches_phase(Phase.Running, timeout=300)

    # The k8sobjects receiver lists pods once per scrape interval, so the new restart count
    # reaching the tap proves it listed them after the restart, which is when a missing RBAC
    # permission would be logged.
    hostname = next(h for h in mdbs.mongot_pod_hostnames() if h.startswith(f"{pod_name}."))
    wait_for_restart_count(metrics_tap, forwarder_target(om, mdbs), hostname, mongot_restart_count())
    forwarder_pods = core_v1.list_namespaced_pod(
        namespace, label_selector=f"app={metrics_forwarder_deployment_name(MDB_RESOURCE_NAME)}"
    ).items
    assert forwarder_pods
    for pod in forwarder_pods:
        logs = core_v1.read_namespaced_pod_log(pod.metadata.name, namespace, container="metrics-forwarder")
        assert "forbidden" not in logs.lower(), logs

    tester = om.get_om_tester(project_name=MDB_RESOURCE_NAME)
    tester.assert_mongot_hosts_converged(mdbs.mongot_pod_hostnames())


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_disable_metrics_forwarder(om: MongoDBOpsManager, mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    """Disable the metrics forwarder and verify cleanup."""
    ensure_nested_objects(mdbs, ["spec", "observability", "metricsForwarder"])
    mdbs["spec"]["observability"]["metricsForwarder"]["mode"] = "disabled"
    mdbs.update()

    wait_for_metrics_forwarder_phase(mdbs, Phase.Disabled)

    # Verify resources are cleaned up
    def check_deployment_deleted():
        try:
            client.AppsV1Api().read_namespaced_deployment(
                metrics_forwarder_deployment_name(MDB_RESOURCE_NAME), mdbs.namespace
            )
            return False
        except ApiException as e:
            return e.status == 404

    run_periodically(
        check_deployment_deleted,
        timeout=60,
        sleep_time=5,
        msg="metrics forwarder Deployment cleanup",
    )
    assert_exports_stop(metrics_tap, mdbs.namespace, metrics_forwarder_deployment_name(MDB_RESOURCE_NAME))

    def check_configmap_deleted():
        try:
            client.CoreV1Api().read_namespaced_config_map(
                metrics_forwarder_configmap_name(MDB_RESOURCE_NAME), mdbs.namespace
            )
            return False
        except ApiException as e:
            return e.status == 404

    run_periodically(
        check_configmap_deleted,
        timeout=60,
        sleep_time=5,
        msg="metrics forwarder ConfigMap cleanup",
    )

    # Disable sweeps all four forwarder kinds: the replicated agent-key Secret and OM CA
    # ConfigMap must go the same way as the Deployment and config ConfigMap.
    core = client.CoreV1Api()
    agent_key_secret = metrics_forwarder_agent_key_secret_name(MDB_RESOURCE_NAME)
    ca_configmap = metrics_forwarder_ca_configmap_name(MDB_RESOURCE_NAME)
    wait_for_resource_deleted(
        lambda: core.read_namespaced_secret(agent_key_secret, mdbs.namespace),
        f"metrics-forwarder agent-key Secret {mdbs.namespace}/{agent_key_secret}",
    )
    wait_for_resource_deleted(
        lambda: core.read_namespaced_config_map(ca_configmap, mdbs.namespace),
        f"metrics-forwarder CA ConfigMap {mdbs.namespace}/{ca_configmap}",
    )

    # Per-cluster surface: with the forwarder disabled, the metricsForwarder sub-phase must
    # drop out of status.clusters (search + loadBalancer stay Running).
    def check_per_cluster_metrics_forwarder_absent():
        mdbs.reload()
        cs = mdbs.get_cluster_status(0)
        return cs is not None and not cs.get("metricsForwarder")

    run_periodically(
        check_per_cluster_metrics_forwarder_absent,
        timeout=120,
        sleep_time=10,
        msg="per-cluster metrics forwarder status cleanup",
    )
    mdbs.assert_cluster_statuses(expected_count=1, expect_managed_lb=True, expect_metrics_forwarder=False)

    # Disabling tears down the forwarder only: the persisted topology state, the
    # Ops Manager host registrations, and the finalizer must survive for a later re-enable.
    client.CoreV1Api().read_namespaced_config_map(
        metrics_forwarder_state_configmap_name(MDB_RESOURCE_NAME), mdbs.namespace
    )
    tester = om.get_om_tester(project_name=MDB_RESOURCE_NAME)
    tester.assert_mongot_hosts_converged(mdbs.mongot_pod_hostnames())
    mdbs.reload()
    finalizers = mdbs["metadata"].get("finalizers") or []
    assert (
        METRICS_FORWARDER_FINALIZER in finalizers
    ), f"finalizer {METRICS_FORWARDER_FINALIZER} must survive a forwarder disable, got {finalizers}"


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_reenabled_forwarder_omits_restart_hostname_on_ambiguous_dns(
    om: MongoDBOpsManager, mdbs: MongoDBSearch, metrics_tap: MetricsTap
):
    forwarder = mdbs["spec"]["observability"]["metricsForwarder"]
    forwarder["mode"] = "enabled"
    # Keep normal ClusterFirst lookups working, but make the cluster suffix ambiguous for restart counts.
    forwarder["deployment"]["spec"]["template"]["spec"]["dnsConfig"] = {"searches": ["svc.other.invalid"]}
    mdbs.update()
    mdbs.assert_reaches_phase(Phase.Running, timeout=300)

    wait_for_metrics_forwarder_phase(mdbs, Phase.Running)

    deployment_name = metrics_forwarder_deployment_name(MDB_RESOURCE_NAME)
    # The re-enabled forwarder exports again, through the same Deployment override.
    assert_forwarder_uses_proxy(mdbs.namespace, deployment_name, metrics_tap.proxy_url)
    wait_for_metrics(
        ExportLog(metrics_tap),
        forwarder_target(om, mdbs),
        mdbs.mongot_pod_hostnames(),
        IDLE_METRICS,
        ambiguous_dns=True,
    )


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_deleting_search_resource_deletes_hosts(om: MongoDBOpsManager, mdbs: MongoDBSearch, metrics_tap: MetricsTap):
    deployment_name = metrics_forwarder_deployment_name(MDB_RESOURCE_NAME)
    configmap_name = metrics_forwarder_configmap_name(MDB_RESOURCE_NAME)
    agent_key_secret = metrics_forwarder_agent_key_secret_name(MDB_RESOURCE_NAME)
    ca_configmap = metrics_forwarder_ca_configmap_name(MDB_RESOURCE_NAME)
    apps = client.AppsV1Api()
    core = client.CoreV1Api()
    apps.read_namespaced_deployment(deployment_name, mdbs.namespace)
    core.read_namespaced_config_map(configmap_name, mdbs.namespace)
    core.read_namespaced_secret(agent_key_secret, mdbs.namespace)

    mdbs.delete()

    tester = om.get_om_tester(project_name=MDB_RESOURCE_NAME)
    tester.assert_mongot_hosts_converged(set())
    wait_for_resource_deleted(
        lambda: apps.read_namespaced_deployment(deployment_name, mdbs.namespace),
        f"metrics-forwarder Deployment {mdbs.namespace}/{deployment_name}",
    )
    assert_exports_stop(metrics_tap, mdbs.namespace, deployment_name)
    wait_for_resource_deleted(
        lambda: core.read_namespaced_config_map(configmap_name, mdbs.namespace),
        f"metrics-forwarder ConfigMap {mdbs.namespace}/{configmap_name}",
    )
    wait_for_resource_deleted(
        lambda: core.read_namespaced_secret(agent_key_secret, mdbs.namespace),
        f"metrics-forwarder agent-key Secret {mdbs.namespace}/{agent_key_secret}",
    )
    wait_for_resource_deleted(
        lambda: core.read_namespaced_config_map(ca_configmap, mdbs.namespace),
        f"metrics-forwarder CA ConfigMap {mdbs.namespace}/{ca_configmap}",
    )

    # The finalizer is released only after the cleanup above, so the CR reading back 404
    # proves the whole pre-deletion path (host dereg + resource sweep) ran to completion.
    wait_for_search_deleted(mdbs)

    # The source picks up the Search deletion on its next reconcile and drops the injected
    # setParameters from the automation config; until then mongods point at a dead proxy.
    def search_parameters_dropped():
        ac_tester = tester.get_automation_config_tester()
        leftovers = []
        for process in ac_tester.get_replica_set_processes(MDB_RESOURCE_NAME):
            set_parameter = process.get("args2_6", {}).get("setParameter", {})
            present = [key for key in SEARCH_SET_PARAMETER_KEYS if key in set_parameter]
            if present:
                leftovers.append(f"{process['name']}: {present}")
        return not leftovers, f"search setParameters still in automation config: {leftovers}"

    run_periodically(
        search_parameters_dropped,
        timeout=300,
        sleep_time=10,
        msg="source automation config to drop the search setParameters",
    )
