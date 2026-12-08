"""Legacy static smoke for a single cluster replica set.

The variant context selects static-ga. The task that runs this test overrides the
architecture to the legacy static value, so the operator installs the legacy static pods.
That is the path a customer gets from the public Helm value
``operator.mdbDefaultArchitecture=static``: no internal switch, no resource annotation.
"""

import pytest
from kubetester import try_load
from kubetester.kubetester import KubernetesTester, assert_statefulset_architecture
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.kubetester import get_default_architecture
from kubetester.mongodb import MongoDB
from kubetester.phase import Phase
from pytest import fixture

RESOURCE_NAME = "legacy-static-replica-set"


@fixture(scope="module")
def replica_set(namespace: str, custom_mdb_version: str, cluster_domain: str) -> MongoDB:
    resource = MongoDB.from_yaml(yaml_fixture("replica-set.yaml"), RESOURCE_NAME, namespace)
    resource.set_version(custom_mdb_version)
    resource["spec"]["clusterDomain"] = cluster_domain
    # The static architecture puts the resource limits on the Agent container.
    resource["spec"]["podSpec"] = {
        "podTemplate": {
            "spec": {
                "containers": [
                    {
                        "name": "mongodb-agent",
                        "resources": {
                            "limits": {"cpu": "1", "memory": "2Gi"},
                            "requests": {"cpu": "0.5", "memory": "1Gi"},
                        },
                    }
                ]
            }
        }
    }
    try_load(resource)
    return resource


@pytest.mark.e2e_legacy_static_replica_set
class TestLegacyStaticReplicaSet(KubernetesTester):
    def test_legacy_static_is_the_selected_architecture(self):
        """The task must run with the legacy static default, not with the variant default."""
        assert get_default_architecture() == "static"

    def test_replica_set_reaches_the_running_phase(self, replica_set: MongoDB):
        replica_set.update()
        replica_set.assert_reaches_phase(Phase.Running, timeout=600)

    def test_statefulset_uses_the_legacy_static_architecture(self, replica_set: MongoDB):
        assert_statefulset_architecture(replica_set.read_statefulset(), "static")

    def test_replica_set_is_connectable(self, replica_set: MongoDB):
        replica_set.assert_connectivity()
