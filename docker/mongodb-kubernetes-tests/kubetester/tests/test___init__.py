import os
import unittest
from unittest.mock import MagicMock, patch

import kubernetes.client
from kubeobject import CustomObject
from kubetester.kubetester import (
    _static_container_skip_marker,
    assert_container_count_with_static,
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

    def test_architecture_assertion_distinguishes_proxy_and_non_static(self):
        cases = (
            ("non-static", ["/opt/scripts/agent-launcher.sh"], None, None, False),
            ("static-ga", ["/mnt/proxy/proxy"], "proxy-image", None, False),
            (
                "static-ga",
                ["bash", "-c", "tail -F -n0 ${MDB_LOG_FILE_MONGODB} mongodb_marker"],
                None,
                True,
                True,
            ),
        )
        for architecture, command, proxy_volume, share_process_namespace, expect_error in cases:
            with self.subTest(architecture=architecture, command=command):
                containers = [kubernetes.client.V1Container(name="mongodb-enterprise-database", command=command)]
                volumes = []
                if architecture != "non-static":
                    agent_env = [
                        kubernetes.client.V1EnvVar(
                            name="MDB_STATIC_CONTAINERS_ARCHITECTURE",
                            value="true" if expect_error else "static-ga",
                        )
                    ]
                    containers.append(
                        kubernetes.client.V1Container(
                            name="mongodb-agent",
                            command=[
                                "/bin/bash",
                                "-c",
                                "exec /mnt/init-database/scripts/agent-launcher.sh",
                            ],
                            env=agent_env,
                        )
                    )
                if proxy_volume is not None:
                    volumes.append(
                        kubernetes.client.V1Volume(
                            name="mongodb-proxy",
                            image=kubernetes.client.V1ImageVolumeSource(reference=proxy_volume),
                        )
                    )
                if architecture == "static-ga" and not expect_error:
                    volumes.append(
                        kubernetes.client.V1Volume(
                            name="mongodb-init-database",
                            image=kubernetes.client.V1ImageVolumeSource(reference="init-image"),
                        )
                    )

                statefulset = kubernetes.client.V1StatefulSet(
                    spec=kubernetes.client.V1StatefulSetSpec(
                        selector=kubernetes.client.V1LabelSelector(match_labels={"app": "test"}),
                        service_name="test",
                        template=kubernetes.client.V1PodTemplateSpec(
                            spec=kubernetes.client.V1PodSpec(
                                containers=containers,
                                volumes=volumes,
                                share_process_namespace=share_process_namespace,
                            )
                        ),
                    )
                )
                if expect_error:
                    with self.assertRaises(AssertionError):
                        assert_statefulset_architecture(statefulset, architecture)
                else:
                    assert_statefulset_architecture(statefulset, architecture)

    def test_architecture_assertion_accepts_legacy_static(self):
        containers = [
            kubernetes.client.V1Container(
                name="mongodb-enterprise-database",
                command=["bash", "-c", "tail -F -n0 ${MDB_LOG_FILE_MONGODB} mongodb_marker"],
            ),
            kubernetes.client.V1Container(
                name="mongodb-agent",
                command=["/usr/local/bin/agent-launcher-shim.sh"],
                env=[kubernetes.client.V1EnvVar(name="MDB_STATIC_CONTAINERS_ARCHITECTURE", value="true")],
            ),
        ]

        def statefulset(share_process_namespace: bool) -> kubernetes.client.V1StatefulSet:
            return kubernetes.client.V1StatefulSet(
                spec=kubernetes.client.V1StatefulSetSpec(
                    selector=kubernetes.client.V1LabelSelector(match_labels={"app": "test"}),
                    service_name="test",
                    template=kubernetes.client.V1PodTemplateSpec(
                        spec=kubernetes.client.V1PodSpec(
                            containers=containers,
                            share_process_namespace=share_process_namespace,
                        )
                    ),
                )
            )

        assert_statefulset_architecture(statefulset(share_process_namespace=True), "static")
        with self.assertRaises(AssertionError):
            assert_statefulset_architecture(statefulset(share_process_namespace=False), "static")


class TestAssertContainerCountWithStatic(unittest.TestCase):
    def test_legacy_static_matches_the_non_static_count(self):
        with patch.dict(os.environ, {"MDB_DEFAULT_ARCHITECTURE": "static"}):
            assert_container_count_with_static(3, 3)
            with self.assertRaises(AssertionError):
                assert_container_count_with_static(4, 3)

    def test_static_ga_matches_the_non_static_count(self):
        with patch.dict(os.environ, {"MDB_DEFAULT_ARCHITECTURE": "static-ga"}):
            assert_container_count_with_static(3, 3)
            with self.assertRaises(AssertionError):
                assert_container_count_with_static(4, 3)

    def test_non_static_has_no_extra_container(self):
        with patch.dict(os.environ, {"MDB_DEFAULT_ARCHITECTURE": "non-static"}):
            assert_container_count_with_static(3, 3)
