"""Legacy static smoke for the Ops Manager AppDB.

The variant context selects static-ga. The task that runs this test overrides the
architecture to the legacy static value, so the operator installs the legacy static AppDB
pods. That is the path a customer gets from the public Helm value
``operator.mdbDefaultArchitecture=static``: no internal switch, no resource annotation.
"""

from typing import Optional

import pytest
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.kubetester import get_default_architecture
from kubetester.opsmanager import MongoDBOpsManager
from kubetester.phase import Phase
from pytest import fixture
from tests.conftest import is_multi_cluster
from tests.opsmanager.withMonitoredAppDB.conftest import enable_multi_cluster_deployment

RESOURCE_NAME = "legacy-static-om-appdb"


@fixture(scope="module")
def ops_manager(namespace: str, custom_version: Optional[str], custom_appdb_version: str) -> MongoDBOpsManager:
    resource = MongoDBOpsManager.from_yaml(yaml_fixture("om_appdb_scram.yaml"), RESOURCE_NAME, namespace)
    resource.set_version(custom_version)
    resource.set_appdb_version(custom_appdb_version)
    if is_multi_cluster():
        enable_multi_cluster_deployment(resource)
    resource.update()
    return resource


def assert_appdb_uses_the_legacy_static_architecture(statefulset, cluster_name: str) -> None:
    """Assert the AppDB pod has the legacy static shape.

    The AppDB has no MDB_STATIC_CONTAINERS_ARCHITECTURE environment variable, so the
    shape is checked on the pod spec and on the mongod container command.
    """
    pod_spec = statefulset.spec.template.spec
    agent_container = next((c for c in pod_spec.containers if c.name == "mongodb-agent"), None)
    assert agent_container is not None, f"{cluster_name}: the AppDB has no Agent container"

    # The legacy static architecture shares the process namespace between the Agent and mongod.
    assert pod_spec.share_process_namespace is True, f"{cluster_name}: the AppDB does not share the process namespace"

    # The static-ga architecture mounts the proxy image and runs mongod under the proxy.
    assert not any(
        volume.name == "mongodb-proxy" for volume in pod_spec.volumes or []
    ), f"{cluster_name}: the AppDB mounts the proxy image"
    mongod_container = next((c for c in pod_spec.containers if c.name == "mongod"), None)
    assert mongod_container is not None, f"{cluster_name}: the AppDB has no mongod container"
    assert mongod_container.command != ["/mnt/proxy/proxy"], f"{cluster_name}: the AppDB mongod runs under the proxy"


@pytest.mark.e2e_legacy_static_appdb
class TestLegacyStaticAppDB:
    def test_legacy_static_is_the_selected_architecture(self):
        """The task must run with the legacy static default, not with the variant default."""
        assert get_default_architecture() == "static"

    def test_appdb_reaches_the_running_phase(self, ops_manager: MongoDBOpsManager):
        ops_manager.om_status().assert_reaches_phase(Phase.Running, timeout=1800)
        ops_manager.appdb_status().assert_reaches_phase(Phase.Running, timeout=1000)

    def test_appdb_uses_the_legacy_static_architecture(self, ops_manager: MongoDBOpsManager):
        for cluster_name, _ in ops_manager.get_appdb_sts_names_in_member_clusters():
            statefulset = ops_manager.read_appdb_statefulset(cluster_name)
            assert_appdb_uses_the_legacy_static_architecture(statefulset, cluster_name)

    def test_appdb_is_connectable(self, ops_manager: MongoDBOpsManager):
        ops_manager.get_appdb_tester().assert_connectivity()
