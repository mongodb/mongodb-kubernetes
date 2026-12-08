"""Legacy static smoke for the OLM install path.

The variant context selects static-ga. The task that runs this test overrides the
architecture to the legacy static value. In this lane the operator comes from an OLM
Subscription, so it reads its default architecture from the Subscription environment
instead of from the Helm value. The Subscription carries the public value "static" and
leaves the internal static-ga switch off, so the operator resolves the legacy static
architecture and installs the legacy static pods.
"""

import pytest
from kubeobject import CustomObject
from kubetester import try_load
from kubetester.kubetester import assert_statefulset_architecture
from kubetester.kubetester import fixture as yaml_fixture
from kubetester.kubetester import get_default_architecture
from kubetester.mongodb import MongoDB
from kubetester.opsmanager import MongoDBOpsManager
from kubetester.phase import Phase
from pytest import fixture
from tests.constants import OPERATOR_NAME
from tests.olm.olm_test_commons import (
    get_catalog_image,
    get_catalog_source_resource,
    get_current_operator_version,
    get_operator_group_resource,
    get_registry_env_vars_for_subscription,
    get_subscription_custom_object,
    list_operator_pods,
    wait_for_operator_ready,
)

OPS_MANAGER_NAME = "legacy-static-olm-om"
RESOURCE_NAME = "legacy-static-olm-replica-set"


@fixture(scope="module")
def catalog_source(namespace: str, version_id: str) -> CustomObject:
    get_operator_group_resource(namespace, namespace).update()
    resource = get_catalog_source_resource(
        namespace, get_catalog_image(f"{get_current_operator_version()}-{version_id}")
    )
    resource.update()
    return resource


@fixture(scope="module")
def subscription(
    namespace: str, catalog_source: CustomObject, operator_installation_config: dict[str, str]
) -> CustomObject:
    env = [
        {"name": "MANAGED_SECURITY_CONTEXT", "value": "false"},
        {"name": "OPERATOR_ENV", "value": "dev"},
        # The operator reads its default architecture from the Subscription environment.
        # The legacy static architecture needs the public value and no internal switch.
        {"name": "MDB_DEFAULT_ARCHITECTURE", "value": get_default_architecture()},
        {"name": "MDB_OPERATOR_TELEMETRY_SEND_ENABLED", "value": "false"},
    ]
    env += get_registry_env_vars_for_subscription(operator_installation_config)
    return get_subscription_custom_object(
        OPERATOR_NAME,
        namespace,
        {
            # The migration channel holds the operator build from the current branch. It has
            # no replaces field, so a fresh install resolves it.
            "channel": "migration",
            "name": "mongodb-kubernetes",
            "source": catalog_source.name,
            "sourceNamespace": namespace,
            "installPlanApproval": "Automatic",
            "config": {"env": env},
        },
    )


@fixture(scope="module")
def ops_manager(namespace: str, custom_version: str, custom_appdb_version: str) -> MongoDBOpsManager:
    resource = MongoDBOpsManager.from_yaml(yaml_fixture("om_appdb_scram.yaml"), OPS_MANAGER_NAME, namespace)
    resource.set_version(custom_version)
    resource.set_appdb_version(custom_appdb_version)
    # The Ops Manager must exist before the replica set can be configured with it.
    resource.update()
    return resource


@fixture(scope="module")
def replica_set(namespace: str, custom_mdb_version: str, ops_manager: MongoDBOpsManager) -> MongoDB:
    resource = MongoDB.from_yaml(yaml_fixture("olm_replica_set_for_om.yaml"), RESOURCE_NAME, namespace)
    resource.set_version(custom_mdb_version)
    resource.configure(ops_manager, "legacy-static-olm")
    # The resource carries no architecture annotation, so the operator default decides the
    # architecture of the pods.
    try_load(resource)
    return resource


@pytest.mark.e2e_legacy_static_olm
class TestLegacyStaticOLM:
    def test_legacy_static_is_the_selected_architecture(self):
        """The task must run with the legacy static default, not with the variant default."""
        assert get_default_architecture() == "static"

    def test_operator_is_installed_with_the_legacy_static_default(self, namespace: str, subscription: CustomObject):
        subscription.update()
        wait_for_operator_ready(namespace, OPERATOR_NAME, f"mongodb-kubernetes.v{get_current_operator_version()}")

        # The helper returns the raw list object and annotates it as a list of pods.
        pods = getattr(list_operator_pods(namespace, OPERATOR_NAME), "items")
        assert pods, "the operator pod was not found"
        env = {e.name: e.value for container in pods[0].spec.containers for e in container.env}
        assert env.get("MDB_DEFAULT_ARCHITECTURE") == "static"
        # The internal switch promotes the static default to static-ga, so it must be absent.
        assert "MDB_STATIC_GA_INTERNAL" not in env

    def test_ops_manager_reaches_the_running_phase(self, ops_manager: MongoDBOpsManager):
        ops_manager.om_status().assert_reaches_phase(Phase.Running, timeout=1800)

    def test_appdb_reaches_the_running_phase(self, ops_manager: MongoDBOpsManager):
        ops_manager.appdb_status().assert_reaches_phase(Phase.Running, timeout=1000)

    def test_replica_set_reaches_the_running_phase(self, replica_set: MongoDB):
        replica_set.update()
        replica_set.assert_reaches_phase(Phase.Running, timeout=900)

    def test_statefulset_uses_the_legacy_static_architecture(self, replica_set: MongoDB):
        assert_statefulset_architecture(replica_set.read_statefulset(), "static")
