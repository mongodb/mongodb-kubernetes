"""KUBE-814: registering the operator's own cluster on Day 2 must not change an existing single-cluster Search.

The Search is the documented shape: one unnamed spec.clusters entry without an index. Day 2 applies the generated
member identity and RBAC to the cluster the operator runs on, registers it with its own operator and opts in to
ClusterMongoDBRole: no reinstall, no Search edit. The Search, its StatefulSet and, in the second lane, its managed
Envoy and metrics forwarder must stay the same healthy objects, and a later edit that pins index 0 must still roll out.

Two existing lanes select it, so no task is added: e2e_search_enterprise_basic (plain Search) and
e2e_search_enterprise_metrics_forwarder_replicaset (Ops Manager only; Envoy and forwarder active). Each lane's sibling
suite shares the namespace, and runs after this module in the forwarder lane, so Day 2 is undone in teardown, on
failure too. Day 2 objects that already exist are never deleted: the test skips. Evergreen recreates kind per task.
"""

import copy
import os
import subprocess
from contextlib import ExitStack
from typing import Any, Callable, Iterator, Optional

import yaml
from kubernetes import client, config
from kubernetes.client.exceptions import ApiException
from kubetester import list_matching_pods, try_load, wait_for_pods_ready, wait_for_statefulset_ready
from kubetester.create_or_replace_from_yaml import get_k8s_api, get_kind
from kubetester.kubetester import (
    ensure_nested_objects,
)
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.kubetester import (
    get_operator_pod_restart_count,
    run_periodically,
    wait_for_operator_pod_present,
    wait_for_operator_pod_restart,
)
from kubetester.mongodb_search import MongoDBSearch
from kubetester.operator import Operator
from kubetester.phase import Phase
from pytest import fixture, mark, skip
from tests.common.search.connectivity import (
    wait_for_all_pods_replaced,
    wait_for_metrics_forwarder_phase,
    wait_for_mongot_pvcs_deleted,
    wait_for_search_deleted,
    wait_for_search_owned_resources_deleted,
)
from tests.common.search.search_deployment_helper import SearchDeploymentHelper
from tests.common.search.search_resource_names import (
    lb_deployment_name,
    metrics_forwarder_deployment_name,
    mongot_statefulset_name,
)
from tests.conftest import (
    generate_and_apply_member_registration,
    generate_and_apply_member_resources,
    get_default_operator,
    local_operator,
)
from tests.constants import LEGACY_CENTRAL_CLUSTER_NAME, OPERATOR_NAME
from tests.search.om_deployment import get_ops_manager

MDB = "mdb-rs"
# The operator restarts when this ConfigMap appears or disappears, to reload its cluster identity.
IDENTITY = "mck-member-cluster"
MEMBER_SERVICE_ACCOUNT = "mck-member-sa"
# What the ClusterMongoDBRole gate (pkg/featuregate) requires of the member ServiceAccount.
GATE_VERBS = ("get", "list", "watch")
MONGOT_CPU = "1500m"  # the operator default is 2


@fixture(scope="module")
def operator(namespace: str, operator_installation_config: dict[str, str]) -> Operator:
    """Day 1, shared with the sibling suites and left in place: operator, Ops Manager, source MongoDB and users."""
    operator = get_default_operator(namespace, operator_installation_config=operator_installation_config)
    operator.wait_for_operator_ready()
    if (ops_manager := get_ops_manager(namespace)) is not None:  # None under Cloud Manager
        ops_manager.update()
        ops_manager.om_status().assert_reaches_phase(Phase.Running, timeout=1200)
        ops_manager.appdb_status().assert_reaches_phase(Phase.Running, timeout=600)
    helper = SearchDeploymentHelper(namespace=namespace, mdb_resource_name=MDB, mdbs_resource_name=MDB)
    mdb = helper.create_replicaset_mdb()
    mdb.update()
    mdb.assert_reaches_phase(Phase.Running, timeout=600)
    helper.deploy_users(
        helper.admin_user_resource("mdb-admin-user"),
        "mdb-admin-user-password",
        helper.user_resource("mdb-user"),
        "mdb-user-password",
        helper.mongot_user_resource(MDB, "search-sync-source"),
        "search-sync-source-password",
    )
    return operator


@fixture(scope="module")
def own_cluster() -> str:
    """The real current kubeconfig context, as the logical name of the cluster the operator runs on. Not
    central_cluster_name, which is the `__default` sentinel in a single-cluster run: no context, no name to register."""
    context = config.list_kube_config_contexts()[1]["name"]
    assert context != LEGACY_CENTRAL_CLUSTER_NAME, f"{LEGACY_CENTRAL_CLUSTER_NAME!r} is a sentinel, not a context"
    return context


@fixture
def undo() -> Iterator[ExitStack]:
    """Runs the cleanups a test registers, the last change first, whether the test passed or failed."""
    with ExitStack() as stack:
        yield stack


def render_member_resources(cluster: str, namespace: str) -> str:
    """Everything Day 2 applies for the cluster, the ClusterMongoDBRole opt-in included."""
    plugin = os.getenv("KUBECTL_MONGODB_PATH", "kubectl-mongodb")
    args = ["cluster", "generate-resources", "--member-cluster", cluster, "--operator-namespace", namespace]
    return subprocess.check_output([plugin, *args, "--operator-clustermongodbrole"], text=True)


def found(call: Callable[..., Any], *args: Any) -> bool:
    """Whether a client call found its object: a 404 is False, any other error is raised, never read as an answer."""
    try:
        call(*args)
    except ApiException as exc:
        if exc.status == 404:
            return False
        raise
    return True


def read_or_delete(verb: str, manifests: str) -> list[str]:
    """Reads or deletes each rendered object through the client, on the current context, and returns those that were
    there. Deleting them all is the inverse of generate_and_apply_member_resources."""
    api_client, present = client.ApiClient(), []
    for doc in filter(None, yaml.safe_load_all(manifests)):
        name, scope = doc["metadata"]["name"], doc["metadata"].get("namespace")
        api = get_k8s_api(api_client, doc)
        call = getattr(api, f"{verb}_namespaced_{get_kind(doc)}" if scope else f"{verb}_{get_kind(doc)}")
        if found(call, name, *([scope] if scope else [])):
            present.append(f"{doc['kind']}/{name}")
    return present


def member_clusters(namespace: str) -> list[dict]:
    return client.CustomObjectsApi().list_namespaced_custom_object(
        group="operator.mongodb.com", version="v1", namespace=namespace, plural="memberclusters"
    )["items"]


def member_service_account_may(namespace: str, verb: str) -> bool:
    """A SubjectAccessReview for the member ServiceAccount, for the access the ClusterMongoDBRole gate checks."""
    review = client.V1SubjectAccessReview(
        spec=client.V1SubjectAccessReviewSpec(
            user=f"system:serviceaccount:{namespace}:{MEMBER_SERVICE_ACCOUNT}",
            groups=["system:serviceaccounts", f"system:serviceaccounts:{namespace}", "system:authenticated"],
            resource_attributes=client.V1ResourceAttributes(
                group="mongodb.com", resource="clustermongodbroles", verb=verb
            ),
        )
    )
    return bool(client.AuthorizationV1Api().create_subject_access_review(review).status.allowed)


def deploy_search(namespace: str, features: bool, undo: ExitStack) -> MongoDBSearch:
    """The documented shape, plus a managed Envoy for the second lane. The sibling suite's Search, same name and shape,
    is restored afterwards; a Search this test created is deleted."""
    mdbs = MongoDBSearch.from_yaml(yaml_fixture("search-minimal.yaml"), namespace=namespace, name=MDB)
    original = copy.deepcopy(mdbs["spec"]) if try_load(mdbs) else None
    if features:
        ensure_nested_objects(mdbs["spec"]["clusters"][0], ["loadBalancer", "managed"])
        mdbs["spec"]["clusters"][0]["replicas"] = 1
    mdbs.update()
    undo.callback(restore_search, mdbs, original)
    mdbs.assert_reaches_phase(Phase.Running, timeout=300)
    return mdbs


def restore_search(mdbs: MongoDBSearch, original: Optional[dict]) -> None:
    if original is None:  # the sibling suite re-creates it, so wait until nothing of it is left, the PVC included
        found(mdbs.delete)
        wait_for_search_deleted(mdbs)
        apps, core = client.AppsV1Api(), client.CoreV1Api()
        wait_for_search_owned_resources_deleted(apps, core, mdbs.namespace, mdbs.name, where="Day 2 cleanup")
        wait_for_mongot_pvcs_deleted(mdbs.namespace, mongot_statefulset_name(MDB))
    else:
        mdbs.load()
        mdbs["spec"] = original
        mdbs.update()
        mdbs.assert_reaches_phase(Phase.Running, timeout=600)


def observe(namespace: str, search: MongoDBSearch, features: bool) -> dict:
    """What Day 2 must leave alone: the Search, its StatefulSet and, with the features, their Deployments."""
    apps = client.AppsV1Api()
    sts = apps.read_namespaced_stateful_set(mongot_statefulset_name(MDB), namespace)
    seen = {
        "search uid": search["metadata"]["uid"],
        "search generation": search.get_generation(),
        "search spec": copy.deepcopy(search["spec"]),
        "statefulset uid": sts.metadata.uid,
        "statefulset generation": sts.metadata.generation,
    }
    if features:  # the baseline waits for the forwarder, so its finalizer is there; elsewhere it may arrive late
        seen["finalizers"] = search["metadata"].get("finalizers")
        for name in (lb_deployment_name(MDB), metrics_forwarder_deployment_name(MDB)):
            seen[f"{name} uid"] = apps.read_namespaced_deployment(name, namespace).metadata.uid
    return seen


def assert_healthy(namespace: str, mdbs: MongoDBSearch, features: bool) -> None:
    if features:
        wait_for_metrics_forwarder_phase(mdbs, Phase.Running)
        for name in (lb_deployment_name(MDB), metrics_forwarder_deployment_name(MDB)):
            wait_for_pods_ready(namespace, name_prefix=name)
        mdbs.assert_lb_status()
    mdbs.assert_cluster_statuses(
        expected_count=1, expect_managed_lb=features, expect_metrics_forwarder=True if features else None
    )


def assert_search_unchanged(namespace: str, mdbs: MongoDBSearch, before: dict, features: bool) -> None:
    """Registering a cluster re-enqueues every Search, and a regression fails it or deletes its objects within
    seconds, so the Search must stay Running and untouched for a minute, not just once."""

    def unchanged(search: MongoDBSearch) -> bool:
        assert search.get_status_phase() != Phase.Failed, f"the Search failed: {search.get_status_message()}"
        assert observe(namespace, search, features) == before
        return search.get_status_phase() == Phase.Running

    mdbs.wait_for(unchanged, timeout=300, persist_for=20, name="the Search to stay unchanged")
    assert_healthy(namespace, mdbs, features)


def remove_day_2(operator: Operator, cluster: str, namespace: str) -> None:
    """Undoes the opt-in, the registration and the identity and RBAC, also after a partial failure: the guard in
    run_day_2 ensured none of it existed before, so all of it is the test's."""
    for member in member_clusters(namespace):
        if member["spec"]["clusterName"] == cluster:
            client.CustomObjectsApi().delete_namespaced_custom_object(
                group="operator.mongodb.com",
                version="v1",
                namespace=namespace,
                plural="memberclusters",
                name=member["metadata"]["name"],
            )
            found(client.CoreV1Api().delete_namespaced_secret, member["spec"]["credentialSecretRef"]["name"], namespace)
    restarts = None if local_operator() else get_operator_pod_restart_count(namespace, OPERATOR_NAME)
    if f"ConfigMap/{IDENTITY}" in read_or_delete("delete", render_member_resources(cluster, namespace)):
        wait_for_operator_pod_restart(namespace, OPERATOR_NAME, restarts, retries=180)
    operator.wait_for_operator_ready()
    operator.wait_for_operator_webhook_ready()


def configure_own_cluster(operator: Operator, cluster: str, namespace: str, undo: ExitStack) -> None:
    """Day 2: identity and RBAC (the operator restarts to load the identity), then registration, with no reinstall."""
    undo.callback(remove_day_2, operator, cluster, namespace)
    restarts = None if local_operator() else wait_for_operator_pod_present(namespace, OPERATOR_NAME)
    generate_and_apply_member_resources([cluster], namespace)
    wait_for_operator_pod_restart(namespace, OPERATOR_NAME, restarts, retries=180)
    operator.wait_for_operator_ready()
    operator.wait_for_operator_webhook_ready()
    generate_and_apply_member_registration([cluster], namespace, central_cluster=cluster)

    def registered() -> tuple[bool, str]:
        states = {
            m["spec"]["clusterName"]: [
                c["status"] for c in m.get("status", {}).get("conditions", []) if c["type"] == "Registered"
            ]
            for m in member_clusters(namespace)
        }
        return states == {cluster: ["True"]}, f"Registered condition by MemberCluster: {states}"

    run_periodically(
        registered, timeout=180, sleep_time=5, msg="the own cluster, and only it, to report Registered=True"
    )


def identities(seen: dict) -> dict:
    """The part of an observation that an edit must not change: object UIDs and the forwarder finalizer."""
    return {k: v for k, v in seen.items() if k.endswith(" uid") or k == "finalizers"}


def roll_out_edit(namespace: str, mdbs: MongoDBSearch, before: dict, features: bool) -> None:
    """Pins index 0 and changes the mongot CPU request; the edit must reach the same StatefulSet, in place."""
    sts_name = mongot_statefulset_name(MDB)
    old_pods = {p.metadata.name: p.metadata.uid for p in list_matching_pods(namespace, name_prefix=sts_name)}
    mdbs.load()
    mdbs["spec"]["clusters"][0].update(index=0, resourceRequirements={"requests": {"cpu": MONGOT_CPU}})
    mdbs.update()

    mdbs.assert_reaches_phase(Phase.Running, timeout=600)  # only once the operator observed the new generation
    wait_for_all_pods_replaced(namespace, old_pods)
    wait_for_statefulset_ready(namespace, sts_name)

    mdbs.load()
    after = observe(namespace, mdbs, features)
    assert identities(after) == identities(before), "the edit recreated an object or dropped the forwarder finalizer"
    assert after["statefulset generation"] > before["statefulset generation"]
    sts = client.AppsV1Api().read_namespaced_stateful_set(sts_name, namespace)
    mongot = next(c for c in sts.spec.template.spec.containers if c.name == "mongot")
    assert mongot.resources.requests["cpu"] == MONGOT_CPU and mdbs["spec"]["clusters"][0]["index"] == 0
    assert_healthy(namespace, mdbs, features)


def run_day_2(namespace: str, operator: Operator, cluster: str, undo: ExitStack, features: bool) -> None:
    # Nothing Day 2 touches may exist yet: it would not be ours to change, and the cleanup deletes it all.
    existing = [f"MemberCluster/{m['metadata']['name']}" for m in member_clusters(namespace)]
    existing += read_or_delete("read", render_member_resources(cluster, namespace))
    if existing:
        skip(f"not touching Day 2 objects that already exist: {existing}")
    if granted := [verb for verb in GATE_VERBS if member_service_account_may(namespace, verb)]:
        skip(f"the member ServiceAccount may already {granted} clustermongodbroles, so the opt-in proves nothing")

    mdbs = deploy_search(namespace, features, undo)
    wait_for_statefulset_ready(namespace, mongot_statefulset_name(MDB))
    clusters = mdbs["spec"]["clusters"]
    assert len(clusters) == 1 and "name" not in clusters[0] and "index" not in clusters[0], clusters
    assert_healthy(namespace, mdbs, features)
    mdbs.load()
    before = observe(namespace, mdbs, features)

    configure_own_cluster(operator, cluster, namespace, undo)
    assert_search_unchanged(namespace, mdbs, before, features)

    generate_and_apply_member_resources([cluster], namespace, operator_cluster_mongodb_role=True)
    run_periodically(
        lambda: all(member_service_account_may(namespace, verb) for verb in GATE_VERBS),
        timeout=60,
        sleep_time=3,
        msg="the member ServiceAccount to be allowed to read ClusterMongoDBRoles",
    )
    assert_search_unchanged(namespace, mdbs, before, features)

    roll_out_edit(namespace, mdbs, before, features)


@mark.e2e_search_enterprise_basic
def test_own_cluster_registration_keeps_search(namespace: str, operator: Operator, own_cluster: str, undo: ExitStack):
    run_day_2(namespace, operator, own_cluster, undo, features=False)


@mark.e2e_search_enterprise_metrics_forwarder_replicaset
def test_own_cluster_registration_keeps_search_with_envoy_and_forwarder(
    namespace: str, operator: Operator, own_cluster: str, undo: ExitStack
):
    run_day_2(namespace, operator, own_cluster, undo, features=True)
