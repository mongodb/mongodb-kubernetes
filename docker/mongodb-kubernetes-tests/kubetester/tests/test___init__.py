import os
import unittest
from unittest.mock import MagicMock, patch

import kubernetes.client
from kubeobject import CustomObject
from kubetester.kubetester import (
    _static_container_skip_marker,
    assert_database_pod_container_count,
    assert_statefulset_architecture,
    get_migration_target_architecture,
    get_static_ga_migration_target,
    with_static_ga_internal,
)


class TestCreateOrUpdate(unittest.TestCase):
    def test_create_or_update_is_not_bound(self):
        api_client = MagicMock()
        custom_object = CustomObject(
            api_client=api_client,
            name="mock",
            namespace="mock",
            plural="mock",
            kind="mock",
            group="mock",
            version="v1",
        )
        custom_object.bound = False
        custom_object.create = MagicMock()

        custom_object.update()

        custom_object.create.assert_called_once()

    def test_create_or_update_is_not_bound_exists_update(self):
        api_client = MagicMock()
        custom_object = CustomObject(
            api_client=api_client,
            name="mock",
            namespace="mock",
            plural="mock",
            kind="mock",
            group="mock",
            version="v1",
        )
        custom_object.bound = False
        custom_object.create = MagicMock()
        custom_object.update = MagicMock()

        custom_object.create.side_effect = kubernetes.client.ApiException(status=409)
        custom_object.update()

        custom_object.update.assert_called_once()
        custom_object.create.assert_called_once()

    def test_create_or_update_is_bound_update(self):
        api_client = MagicMock()
        custom_object = CustomObject(
            api_client=api_client,
            name="mock",
            namespace="mock",
            plural="mock",
            kind="mock",
            group="mock",
            version="v1",
        )
        custom_object.bound = True
        custom_object.update = MagicMock()
        custom_object.load = MagicMock()

        custom_object.update()
        custom_object.update.assert_called_once()
        custom_object.load.assert_not_called()

    def test_create_or_update_is_bound_update_409_10_times(self):
        custom_object = CustomObject(
            api_client=MagicMock(),
            name="mock",
            namespace="mock",
            plural="mock",
            kind="mock",
            group="mock",
            version="v1",
        )
        loaded_object = CustomObject(
            api_client=MagicMock(),
            name="mock",
            namespace="mock",
            plural="mock",
            kind="mock",
            group="mock",
            version="v1",
        )
        loaded_object["spec"] = {"my": "test"}

        custom_object.bound = True
        custom_object.update = MagicMock()
        custom_object.api.get_namespaced_custom_object = MagicMock()
        custom_object.api.get_namespaced_custom_object.return_value = loaded_object

        exception_count = 0

        def raise_exception():
            nonlocal exception_count
            exception_count += 1
            raise kubernetes.client.ApiException(status=409)

        custom_object.update.side_effect = raise_exception

        with self.assertRaises(Exception) as context:
            custom_object.update()
        self.assertTrue("Tried client side merge" in str(context.exception))

        custom_object.update.assert_called()
        assert exception_count == 10

    def test_create_or_update_is_bound_update_409_few_times(self):
        api_client = MagicMock()
        object_to_api_server = CustomObject(
            api_client=api_client,
            name="mock",
            namespace="mock",
            plural="mock",
            kind="mock",
            group="mock",
            version="v1",
        )
        object_from_api_server = CustomObject(
            api_client=api_client,
            name="mock",
            namespace="mock",
            plural="mock",
            kind="mock",
            group="mock",
            version="v1",
        )

        object_to_api_server["spec"] = {"override": "test"}
        object_to_api_server["status"] = {"status": "pending"}

        object_from_api_server["spec"] = {"my": "test"}
        object_from_api_server["status"] = {"status": "running"}

        object_to_api_server.bound = True
        object_to_api_server.update = MagicMock()
        object_to_api_server.api.get_namespaced_custom_object = MagicMock()
        object_to_api_server.api.get_namespaced_custom_object.return_value = object_from_api_server

        exception_count = 0

        def raise_exception():
            nonlocal exception_count
            exception_count += 1
            if exception_count < 3:
                raise kubernetes.client.ApiException(status=409)

        object_to_api_server.update.side_effect = raise_exception

        object_to_api_server.update()
        object_to_api_server.update.assert_called()
        object_to_api_server.api.get_namespaced_custom_object.assert_called()

        # assert specs were taken from object_to_api_server
        assert object_to_api_server["spec"] == {"override": "test"}

        # assert status is taken from object_from_api_server
        assert object_to_api_server["status"] == {"status": "running"}


class TestStaticGAArchitecture(unittest.TestCase):
    def test_operator_install_selects_static_ga_through_the_internal_switch(self):
        config = with_static_ga_internal(
            {"operator.mdbDefaultArchitecture": "static-ga", "customEnvVars": "OM_DEBUG_HTTP=true"}
        )
        self.assertEqual(config["operator.mdbDefaultArchitecture"], "static")
        self.assertEqual(config["customEnvVars"], r"OM_DEBUG_HTTP=true\&MDB_STATIC_GA_INTERNAL=true")

    def test_operator_install_leaves_the_public_defaults_unchanged(self):
        for architecture in ("static", "non-static"):
            with self.subTest(architecture=architecture):
                source = {"operator.mdbDefaultArchitecture": architecture}
                config = with_static_ga_internal(source)
                self.assertEqual(config, source)
                self.assertIsNot(config, source)

    def test_migration_target_and_skip_marker(self):
        """The variant default covers non-static to static-ga and static/static-ga to non-static."""
        for current, expected, skipped in (
            ("non-static", "static-ga", False),
            ("static", "non-static", True),
            ("static-ga", "non-static", False),
        ):
            with self.subTest(current=current), patch.dict(os.environ, {"MDB_DEFAULT_ARCHITECTURE": current}):
                self.assertEqual(get_migration_target_architecture(), expected)
                self.assertEqual(_static_container_skip_marker().mark.args[0], skipped)

    def test_supported_transitions_never_start_from_static_ga(self):
        """static-ga is a target in every supported transition, never a source.

        The supported set is static to static-ga, non-static to static-ga and non-static to static. The
        variant default produces only two of them, so the migration tests name the target explicitly and
        split the pairs across variants: no single resource can walk all three.
        """
        self.assertEqual(get_static_ga_migration_target(), "static-ga")

        supported = {("static", "static-ga"), ("non-static", "static-ga"), ("non-static", "static")}
        self.assertFalse([pair for pair in supported if pair[0] == "static-ga"])

        # Only the non-static default produces a supported pair. The static and static-ga defaults derive
        # non-static, which is not a supported transition, so the migration tests name their target instead
        # of calling get_migration_target_architecture().
        for current, is_supported in (("non-static", True), ("static", False), ("static-ga", False)):
            with self.subTest(current=current), patch.dict(os.environ, {"MDB_DEFAULT_ARCHITECTURE": current}):
                pair = (current, get_migration_target_architecture())
                self.assertEqual(pair in supported, is_supported, pair)

    def test_architecture_assertion_reads_the_agent_label(self):
        def statefulset(architecture: str | None) -> kubernetes.client.V1StatefulSet:
            containers = [kubernetes.client.V1Container(name="mongodb-enterprise-database")]
            if architecture is not None:
                containers.append(
                    kubernetes.client.V1Container(
                        name="mongodb-agent",
                        env=[kubernetes.client.V1EnvVar(name="MDB_STATIC_CONTAINERS_ARCHITECTURE", value=architecture)],
                    )
                )
            return kubernetes.client.V1StatefulSet(
                spec=kubernetes.client.V1StatefulSetSpec(
                    selector=kubernetes.client.V1LabelSelector(match_labels={"app": "test"}),
                    service_name="test",
                    template=kubernetes.client.V1PodTemplateSpec(
                        spec=kubernetes.client.V1PodSpec(containers=containers),
                    ),
                )
            )

        assert_statefulset_architecture(statefulset("static-ga"), "static-ga")
        assert_statefulset_architecture(statefulset("true"), "static")
        with self.assertRaises(AssertionError):
            assert_statefulset_architecture(statefulset(None), "static-ga")
        with self.assertRaises(AssertionError):
            assert_statefulset_architecture(statefulset("true"), "static-ga")


class TestDatabasePodContainerCount(unittest.TestCase):
    def test_the_count_per_architecture(self):
        for architecture, expected in (("static", 3), ("static-ga", 3), ("non-static", 2)):
            with (
                self.subTest(architecture=architecture),
                patch.dict(os.environ, {"MDB_DEFAULT_ARCHITECTURE": architecture}),
            ):
                assert_database_pod_container_count(expected)
                with self.assertRaises(AssertionError):
                    assert_database_pod_container_count(expected + 1)
