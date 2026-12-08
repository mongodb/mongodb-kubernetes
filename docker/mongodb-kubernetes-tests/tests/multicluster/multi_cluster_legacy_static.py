"""Legacy static smoke for a multi cluster replica set.

The variant context selects static-ga. The task that runs this test overrides the
architecture to the legacy static value, so the operator installs the legacy static pods
in every member cluster. That is the path a customer gets from the public Helm value
``operator.mdbDefaultArchitecture=static``: no internal switch, no resource annotation.
"""

import kubernetes
import pytest
from kubetester import try_load
from kubetester.kubetester import KubernetesTester, assert_statefulset_architecture
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.kubetester import get_default_architecture
from kubetester.mongodb_multi import MongoDBMulti
from kubetester.multicluster_client import MultiClusterClient
from kubetester.operator import Operator
from kubetester.phase import Phase
from pytest import fixture
from tests.multicluster.conftest import cluster_spec_list

RESOURCE_NAME = "legacy-static-multi-replica-set"


@fixture(scope="module")
def mongodb_multi(
    central_cluster_client: kubernetes.client.ApiClient,
    namespace: str,
    member_cluster_names: list[str],
    custom_mdb_version: str,
) -> MongoDBMulti:
    resource = MongoDBMulti.from_yaml(yaml_fixture("mongodb-multi.yaml"), RESOURCE_NAME, namespace)
    resource.set_version(custom_mdb_version)
    # The member count per cluster follows the variant, because the matrix has both a
    # two cluster and a three cluster variant.
    resource["spec"]["clusterSpecList"] = cluster_spec_list(member_cluster_names, [2] * len(member_cluster_names))
    resource.api = kubernetes.client.CustomObjectsApi(central_cluster_client)
    try_load(resource)
    return resource


@pytest.mark.e2e_legacy_static_multi_cluster_replica_set
class TestLegacyStaticMultiClusterReplicaSet(KubernetesTester):
    def test_legacy_static_is_the_selected_architecture(self):
        """The task must run with the legacy static default, not with the variant default."""
        assert get_default_architecture() == "static"

    def test_deploy_operator(self, multi_cluster_operator: Operator):
        multi_cluster_operator.wait_for_operator_ready()

    def test_replica_set_reaches_the_running_phase(self, mongodb_multi: MongoDBMulti):
        mongodb_multi.update()
        mongodb_multi.assert_reaches_phase(Phase.Running, timeout=700)

    def test_statefulsets_use_the_legacy_static_architecture(
        self, mongodb_multi: MongoDBMulti, member_cluster_clients: list[MultiClusterClient]
    ):
        statefulsets = mongodb_multi.read_statefulsets(member_cluster_clients)
        assert statefulsets, "no member cluster reported a statefulset"
        for cluster_name, statefulset in statefulsets.items():
            assert_statefulset_architecture(statefulset, "static"), f"{cluster_name} is not legacy static"

    def test_replica_set_is_connectable(self, mongodb_multi: MongoDBMulti):
        mongodb_multi.assert_connectivity()
