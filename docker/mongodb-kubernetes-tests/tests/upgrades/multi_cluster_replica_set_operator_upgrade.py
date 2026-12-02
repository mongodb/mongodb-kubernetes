import json
from typing import Dict, List

import kubernetes
from kubernetes import client
from kubetester import create_or_update_secret, read_configmap, read_secret, try_load, wait_until
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.mongodb_multi import MongoDBMulti
from kubetester.mongodb_user import MongoDBUser
from kubetester.multicluster_client import MultiClusterClient
from kubetester.phase import Phase
from pytest import fixture, mark
from tests import test_logger
from tests.conftest import (
    get_multi_cluster_operator,
    install_official_operator,
    log_deployments_info,
)
from tests.multicluster.conftest import cluster_spec_list

logger = test_logger.get_test_logger(__name__)

"""
e2e_multi_cluster_replica_set_operator_upgrade ensures that the MongoDBMultiCluster deployment state, which the dev
operator keeps in the <name>-mdbmc-state ConfigMap and still dual-writes to annotations, survives upgrading from the
latest released operator (annotation-only state) and downgrading back to it.

The workflow of this test is the following
Install released Operator -> Deploy MongoDBMultiCluster with a cluster mapping that is not in cluster name order
-> Upgrade operator (dev version) -> Scale up -> Downgrade operator to the released version -> Scale up
-> Upgrade operator again (the released operator advanced the annotations, leaving the ConfigMap stale)
-> Delete the resource
At each step we verify that the state is correct and that no process, member id or StatefulSet changed unexpectedly.
"""

MDB_RESOURCE = "multi-replica-set-upgrade"
USER_RESOURCE = "multi-replica-set-upgrade-user"
USER_NAME = "my-user-1"
USER_DATABASE = "admin"
PASSWORD_SECRET_NAME = "mms-user-1-password"
USER_PASSWORD = "my-password"
STATE_CONFIGMAP_NAME = f"{MDB_RESOURCE}-mdbmc-state"
CONNECTION_STRING_SECRET_NAME = f"{MDB_RESOURCE}-{USER_RESOURCE}-{USER_DATABASE}"

ANNOTATION_LAST_ACHIEVED_SPEC = "mongodb.com/v1.lastSuccessfulConfiguration"
ANNOTATION_CLUSTER_MAPPING = "mongodb.com/v1.lastClusterNumMapping"
ANNOTATION_MEMBER_IDS = "mongodb.com/v1.lastAchievedRsMemberIds"
ANNOTATION_ROLES = "mongodb.com/v1.lastConfiguredRoles"

# Snapshots of the deployment taken after each phase, to be compared with the next one.
snapshots: Dict[str, dict] = {}


@fixture(scope="module")
def mongodb_multi(
    central_cluster_client: kubernetes.client.ApiClient,
    namespace: str,
    member_cluster_names: List[str],
    custom_mdb_version: str,
) -> MongoDBMulti:
    resource = MongoDBMulti.from_yaml(yaml_fixture("mongodb-multi.yaml"), MDB_RESOURCE, namespace)
    resource.set_version(custom_mdb_version)
    resource["spec"]["persistent"] = False
    resource["spec"]["security"] = {"authentication": {"enabled": True, "modes": ["SCRAM"]}}
    # Cluster indexes are assigned in spec order: the first cluster listed here gets index 0, which is not the
    # first cluster in name order.
    resource["spec"]["clusterSpecList"] = cluster_spec_list(
        [member_cluster_names[2], member_cluster_names[1]], [2, 1]
    )
    resource.api = kubernetes.client.CustomObjectsApi(central_cluster_client)

    try_load(resource)
    return resource


@fixture(scope="module")
def mongodb_user(central_cluster_client: kubernetes.client.ApiClient, namespace: str) -> MongoDBUser:
    resource = MongoDBUser.from_yaml(yaml_fixture("scram-sha-user.yaml"), USER_RESOURCE, namespace)
    resource["spec"]["username"] = USER_NAME
    resource["spec"]["passwordSecretKeyRef"] = {"name": PASSWORD_SECRET_NAME, "key": "password"}
    resource["spec"]["mongodbResourceRef"]["name"] = MDB_RESOURCE
    resource.api = kubernetes.client.CustomObjectsApi(central_cluster_client)

    try_load(resource)
    return resource


def read_state_configmap(namespace: str, central_cluster_client: client.ApiClient) -> dict:
    return json.loads(read_configmap(namespace, STATE_CONFIGMAP_NAME, central_cluster_client)["state"])


def state_configmap_exists(namespace: str, central_cluster_client: client.ApiClient) -> bool:
    try:
        read_configmap(namespace, STATE_CONFIGMAP_NAME, central_cluster_client)
        return True
    except client.ApiException as e:
        if e.status == 404:
            return False
        raise


def members_by_cluster(spec: dict) -> Dict[str, int]:
    return {item["clusterName"]: item["members"] for item in spec["clusterSpecList"]}


def read_annotation_state(mongodb_multi: MongoDBMulti) -> dict:
    mongodb_multi.load()
    annotations = mongodb_multi["metadata"]["annotations"]
    return {
        "clusterMapping": json.loads(annotations[ANNOTATION_CLUSTER_MAPPING]),
        "members": members_by_cluster(json.loads(annotations[ANNOTATION_LAST_ACHIEVED_SPEC])),
        "memberIds": json.loads(annotations[ANNOTATION_MEMBER_IDS])[MDB_RESOURCE],
        "roles": json.loads(annotations.get(ANNOTATION_ROLES, "[]")),
    }


def assert_state_configmap_matches_annotations(
    mongodb_multi: MongoDBMulti, namespace: str, central_cluster_client: client.ApiClient
):
    from_annotations = read_annotation_state(mongodb_multi)
    state = read_state_configmap(namespace, central_cluster_client)
    assert state["clusterMapping"] == from_annotations["clusterMapping"]
    assert members_by_cluster(state["lastAchievedSpec"]) == from_annotations["members"]
    assert state["lastAchievedRsMemberIds"] == from_annotations["memberIds"]
    assert (state["lastConfiguredRoles"] or []) == from_annotations["roles"]


def take_snapshot(
    mongodb_multi: MongoDBMulti,
    namespace: str,
    member_cluster_clients: List[MultiClusterClient],
) -> dict:
    ac = mongodb_multi.get_automation_config_tester()
    statefulsets = {}
    pods = {}
    connection_strings = {}
    for mcc in member_cluster_clients:
        for sts in mcc.list_namespaced_stateful_sets(namespace).items:
            if sts.metadata.name.startswith(f"{MDB_RESOURCE}-"):
                statefulsets[(mcc.cluster_name, sts.metadata.name)] = sts.metadata.uid
        for pod in mcc.core_v1_api().list_namespaced_pod(namespace).items:
            if pod.metadata.name.startswith(f"{MDB_RESOURCE}-"):
                pods[(mcc.cluster_name, pod.metadata.name)] = pod.metadata.uid
        try:
            connection_strings[mcc.cluster_name] = read_secret(
                namespace, CONNECTION_STRING_SECRET_NAME, api_client=mcc.api_client
            )
        except client.ApiException as e:
            if e.status != 404:
                raise
    return {
        "acVersion": ac.automation_config["version"],
        "memberIds": {m["host"]: m["_id"] for m in ac.get_replica_set_members(MDB_RESOURCE)},
        "statefulsets": statefulsets,
        "pods": pods,
        "connectionStrings": connection_strings,
    }


def assert_deployment_preserved(before: dict, after: dict, scaled: bool = False):
    """
    StatefulSets are never recreated and existing members keep their ids and process names. When nothing was scaled,
    the automation config version, the pod set and the connection strings are unchanged too.
    Pod UIDs and StatefulSet revisions are not compared: a new operator version changes the pod template (image
    tags), which rolls the pods without the state being involved.
    """
    for key, uid in before["statefulsets"].items():
        assert after["statefulsets"].get(key) == uid, f"StatefulSet {key} was recreated"
    for host, member_id in before["memberIds"].items():
        assert after["memberIds"].get(host) == member_id, f"Member {host} changed id or process name"
    if scaled:
        return
    assert after["memberIds"] == before["memberIds"]
    assert set(after["pods"]) == set(before["pods"])
    assert after["acVersion"] == before["acVersion"]
    assert after["connectionStrings"] == before["connectionStrings"]


def install_released_operator(
    namespace: str,
    managed_security_context: str,
    operator_installation_config: Dict[str, str],
    central_cluster_name: str,
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
):
    operator = install_official_operator(
        namespace,
        managed_security_context,
        operator_installation_config,
        central_cluster_name,
        central_cluster_client,
        member_cluster_clients,
        member_cluster_names,
    )
    operator.wait_for_operator_ready()
    log_deployments_info(namespace)


def install_dev_operator(
    namespace: str,
    central_cluster_name: str,
    multi_cluster_operator_installation_config: Dict[str, str],
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
):
    operator = get_multi_cluster_operator(
        namespace,
        central_cluster_name,
        multi_cluster_operator_installation_config,
        central_cluster_client,
        member_cluster_clients,
        member_cluster_names,
        apply_crds_first=True,
    )
    operator.wait_for_operator_ready()
    log_deployments_info(namespace)


def set_cluster_members(mongodb_multi: MongoDBMulti, cluster_name: str, members: int):
    mongodb_multi.load()
    for item in mongodb_multi["spec"]["clusterSpecList"]:
        if item["clusterName"] == cluster_name:
            item["members"] = members
    mongodb_multi.update()


@mark.e2e_multi_cluster_replica_set_operator_upgrade
class TestReleasedOperator:
    def test_install_latest_official_operator(
        self,
        namespace: str,
        managed_security_context: str,
        operator_installation_config: Dict[str, str],
        central_cluster_name: str,
        central_cluster_client: client.ApiClient,
        member_cluster_clients: List[MultiClusterClient],
        member_cluster_names: List[str],
    ):
        install_released_operator(
            namespace,
            managed_security_context,
            operator_installation_config,
            central_cluster_name,
            central_cluster_client,
            member_cluster_clients,
            member_cluster_names,
        )

    def test_create_mongodb_multi(self, mongodb_multi: MongoDBMulti):
        mongodb_multi.update()
        mongodb_multi.assert_reaches_phase(Phase.Running, timeout=800)

    def test_add_cluster(self, mongodb_multi: MongoDBMulti, member_cluster_names: List[str]):
        mongodb_multi.load()
        mongodb_multi["spec"]["clusterSpecList"].append({"clusterName": member_cluster_names[0], "members": 1})
        mongodb_multi.update()
        mongodb_multi.assert_reaches_phase(Phase.Running, timeout=1200)

    def test_remove_cluster(self, mongodb_multi: MongoDBMulti, member_cluster_names: List[str]):
        mongodb_multi.load()
        mongodb_multi["spec"]["clusterSpecList"] = [
            item for item in mongodb_multi["spec"]["clusterSpecList"] if item["clusterName"] != member_cluster_names[1]
        ]
        mongodb_multi.update()
        mongodb_multi.assert_reaches_phase(Phase.Running, timeout=1200)

    def test_add_removed_cluster_back(self, mongodb_multi: MongoDBMulti, member_cluster_names: List[str]):
        mongodb_multi.load()
        mongodb_multi["spec"]["clusterSpecList"].append({"clusterName": member_cluster_names[1], "members": 1})
        mongodb_multi.update()
        mongodb_multi.assert_reaches_phase(Phase.Running, timeout=1200)

    def test_create_mongodb_user(
        self, namespace: str, central_cluster_client: client.ApiClient, mongodb_user: MongoDBUser
    ):
        create_or_update_secret(
            namespace=namespace,
            name=PASSWORD_SECRET_NAME,
            data={"password": USER_PASSWORD},
            api_client=central_cluster_client,
        )
        mongodb_user.update()
        mongodb_user.assert_reaches_phase(Phase.Updated, timeout=300)

    def test_state_is_in_annotations_only(
        self,
        mongodb_multi: MongoDBMulti,
        namespace: str,
        central_cluster_client: client.ApiClient,
        member_cluster_names: List[str],
    ):
        # The state ConfigMap does not exist before the first reconcile of an operator that writes it.
        assert not state_configmap_exists(namespace, central_cluster_client)
        state = read_annotation_state(mongodb_multi)
        assert state["clusterMapping"] == {
            member_cluster_names[2]: 0,
            member_cluster_names[1]: 1,
            member_cluster_names[0]: 2,
        }
        assert state["members"] == {name: members for name, members in zip(member_cluster_names, [1, 1, 2])}

    def test_record_deployment_before_upgrade(
        self,
        mongodb_multi: MongoDBMulti,
        namespace: str,
        member_cluster_clients: List[MultiClusterClient],
    ):
        snapshots["released"] = take_snapshot(mongodb_multi, namespace, member_cluster_clients)
        assert snapshots["released"]["memberIds"]
        assert snapshots["released"]["connectionStrings"]


@mark.e2e_multi_cluster_replica_set_operator_upgrade
class TestUpgradeToDevOperator:
    def test_upgrade_operator(
        self,
        namespace: str,
        central_cluster_name: str,
        multi_cluster_operator_installation_config: Dict[str, str],
        central_cluster_client: client.ApiClient,
        member_cluster_clients: List[MultiClusterClient],
        member_cluster_names: List[str],
    ):
        install_dev_operator(
            namespace,
            central_cluster_name,
            multi_cluster_operator_installation_config,
            central_cluster_client,
            member_cluster_clients,
            member_cluster_names,
        )

    def test_mongodb_multi_reconciled(self, mongodb_multi: MongoDBMulti):
        mongodb_multi.assert_abandons_phase(phase=Phase.Running, timeout=300)
        mongodb_multi.assert_reaches_phase(Phase.Running, timeout=1200)

    def test_state_configmap_matches_annotations(
        self, mongodb_multi: MongoDBMulti, namespace: str, central_cluster_client: client.ApiClient
    ):
        assert_state_configmap_matches_annotations(mongodb_multi, namespace, central_cluster_client)

    def test_deployment_unchanged_after_upgrade(
        self,
        mongodb_multi: MongoDBMulti,
        namespace: str,
        member_cluster_clients: List[MultiClusterClient],
    ):
        snapshots["dev"] = take_snapshot(mongodb_multi, namespace, member_cluster_clients)
        assert_deployment_preserved(snapshots["released"], snapshots["dev"])

    def test_scale_up(self, mongodb_multi: MongoDBMulti, member_cluster_names: List[str]):
        set_cluster_members(mongodb_multi, member_cluster_names[0], 2)
        mongodb_multi.assert_reaches_phase(Phase.Running, timeout=1200)

    def test_state_after_scale_up(
        self,
        mongodb_multi: MongoDBMulti,
        namespace: str,
        central_cluster_client: client.ApiClient,
        member_cluster_clients: List[MultiClusterClient],
        member_cluster_names: List[str],
    ):
        assert_state_configmap_matches_annotations(mongodb_multi, namespace, central_cluster_client)
        assert members_by_cluster(read_state_configmap(namespace, central_cluster_client)["lastAchievedSpec"]) == {
            name: members for name, members in zip(member_cluster_names, [2, 1, 2])
        }
        snapshots["dev_scaled"] = take_snapshot(mongodb_multi, namespace, member_cluster_clients)
        assert_deployment_preserved(snapshots["dev"], snapshots["dev_scaled"], scaled=True)


@mark.e2e_multi_cluster_replica_set_operator_upgrade
class TestDowngradeToReleasedOperator:
    def test_downgrade_operator(
        self,
        namespace: str,
        managed_security_context: str,
        operator_installation_config: Dict[str, str],
        central_cluster_name: str,
        central_cluster_client: client.ApiClient,
        member_cluster_clients: List[MultiClusterClient],
        member_cluster_names: List[str],
    ):
        install_released_operator(
            namespace,
            managed_security_context,
            operator_installation_config,
            central_cluster_name,
            central_cluster_client,
            member_cluster_clients,
            member_cluster_names,
        )

    def test_mongodb_multi_reconciled(self, mongodb_multi: MongoDBMulti):
        mongodb_multi.assert_reaches_phase(Phase.Running, timeout=1200)

    def test_deployment_unchanged_after_downgrade(
        self,
        mongodb_multi: MongoDBMulti,
        namespace: str,
        member_cluster_clients: List[MultiClusterClient],
    ):
        snapshots["released_again"] = take_snapshot(mongodb_multi, namespace, member_cluster_clients)
        assert_deployment_preserved(snapshots["dev_scaled"], snapshots["released_again"])

    def test_scale_up_with_released_operator(self, mongodb_multi: MongoDBMulti, member_cluster_names: List[str]):
        set_cluster_members(mongodb_multi, member_cluster_names[1], 2)
        mongodb_multi.assert_reaches_phase(Phase.Running, timeout=1200)

    def test_annotations_are_fresh_and_state_configmap_is_stale(
        self,
        mongodb_multi: MongoDBMulti,
        namespace: str,
        central_cluster_client: client.ApiClient,
        member_cluster_names: List[str],
    ):
        from_annotations = read_annotation_state(mongodb_multi)
        assert from_annotations["members"] == {name: members for name, members in zip(member_cluster_names, [2, 2, 2])}
        stale = read_state_configmap(namespace, central_cluster_client)
        assert members_by_cluster(stale["lastAchievedSpec"]) != from_annotations["members"]

    def test_record_deployment_after_released_scale(
        self,
        mongodb_multi: MongoDBMulti,
        namespace: str,
        member_cluster_clients: List[MultiClusterClient],
    ):
        snapshots["released_scaled"] = take_snapshot(mongodb_multi, namespace, member_cluster_clients)
        assert_deployment_preserved(snapshots["released_again"], snapshots["released_scaled"], scaled=True)


@mark.e2e_multi_cluster_replica_set_operator_upgrade
class TestUpgradeAgainToDevOperator:
    def test_upgrade_operator(
        self,
        namespace: str,
        central_cluster_name: str,
        multi_cluster_operator_installation_config: Dict[str, str],
        central_cluster_client: client.ApiClient,
        member_cluster_clients: List[MultiClusterClient],
        member_cluster_names: List[str],
    ):
        install_dev_operator(
            namespace,
            central_cluster_name,
            multi_cluster_operator_installation_config,
            central_cluster_client,
            member_cluster_clients,
            member_cluster_names,
        )

    def test_mongodb_multi_reconciled(self, mongodb_multi: MongoDBMulti):
        mongodb_multi.assert_abandons_phase(phase=Phase.Running, timeout=300)
        mongodb_multi.assert_reaches_phase(Phase.Running, timeout=1200)

    def test_state_configmap_adopts_annotations(
        self,
        mongodb_multi: MongoDBMulti,
        namespace: str,
        central_cluster_client: client.ApiClient,
        member_cluster_names: List[str],
    ):
        assert_state_configmap_matches_annotations(mongodb_multi, namespace, central_cluster_client)
        state = read_state_configmap(namespace, central_cluster_client)
        assert members_by_cluster(state["lastAchievedSpec"]) == {
            name: members for name, members in zip(member_cluster_names, [2, 2, 2])
        }

    def test_deployment_unchanged_after_second_upgrade(
        self,
        mongodb_multi: MongoDBMulti,
        namespace: str,
        member_cluster_clients: List[MultiClusterClient],
    ):
        after = take_snapshot(mongodb_multi, namespace, member_cluster_clients)
        assert_deployment_preserved(snapshots["released_scaled"], after)


@mark.e2e_multi_cluster_replica_set_operator_upgrade
class TestDeletion:
    def test_delete_mongodb_multi(self, mongodb_multi: MongoDBMulti):
        mongodb_multi.delete()

        def wait_for_deleted() -> bool:
            try:
                mongodb_multi.load()
                return False
            except kubernetes.client.ApiException as e:
                return e.status == 404

        wait_until(wait_for_deleted, timeout=300)

    def test_state_configmap_is_garbage_collected(self, namespace: str, central_cluster_client: client.ApiClient):
        wait_until(
            lambda: not state_configmap_exists(namespace, central_cluster_client),
            timeout=120,
            message="Waiting for the state ConfigMap to be garbage collected",
        )
