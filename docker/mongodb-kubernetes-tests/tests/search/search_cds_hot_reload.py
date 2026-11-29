"""E2E test: Envoy CDS hot-reload does not break active cursors.

Proves that filesystem xDS CDS reload does not disrupt in-flight gRPC streams.
The test opens a paging cursor, changes spec.clusters[].loadBalancer.managed.circuitBreaker on the
MongoDBSearch resource, waits for envoy to reload the rendered CDS, then
verifies the cursor still works.
"""

from __future__ import annotations

from typing import Callable

import pytest
from kubetester.kubetester import KubernetesTester, run_periodically
from kubetester.mongodb_search import MongoDBSearch
from pytest import fixture
from tests import test_logger
from tests.common.mongodb_tools_pod import mongodb_tools_pod
from tests.common.mongodb_tools_pod.mongodb_tools_pod import get_tools_pod
from tests.common.search import search_resource_names
from tests.common.search.background_availability_tester import SearchAvailabilityBackgroundTester, assert_no_outage
from tests.common.search.bootstrap_test_mixins import (
    InstallOperatorTests,
    MongoDBDeploymentConfig,
    MongoDBShardedDeploymentTests,
    SampleDataAndIndexConfig,
    SearchDeploymentConfig,
    SearchShardedDeploymentTests,
    SearchShardedSampleDataAndIndex,
)
from tests.common.search.connectivity import SearchConnectivityTool
from tests.common.search.sharded_search_helper import sharded_search_tester
from tests.conftest import get_namespace

logger = test_logger.get_test_logger(__name__)

pytestmark = pytest.mark.e2e_search_cds_hot_reload

NAMESPACE = get_namespace()
MDB = MongoDBDeploymentConfig(mdb_resource_name="mdb-sh-cds-reload", shard_count=2)
SEARCH = SearchDeploymentConfig()
MDBS_NAME = MDB.mdb_resource_name


def _user_tool(namespace: str) -> SearchConnectivityTool:
    return SearchConnectivityTool(sharded_search_tester(MDBS_NAME, namespace, MDB.user_name, MDB.user_password))


def _load_mdbs(namespace: str) -> MongoDBSearch:
    resource = MongoDBSearch(name=MDBS_NAME, namespace=namespace)
    resource.load()
    return resource


class TestInstallOperator(InstallOperatorTests):
    pass


class TestMongoDBShardedDeployment(MongoDBShardedDeploymentTests):
    namespace = NAMESPACE
    mdb_config = MDB
    search_config = SEARCH


class TestSearchShardedDeployment(SearchShardedDeploymentTests):
    namespace = NAMESPACE
    mdb_config = MDB
    search_config = SEARCH


class TestSampleData(SearchShardedSampleDataAndIndex):
    mdb_config = MDB
    # ~70k corpus (≈21k restored + 50k synthetic) so the paging cursor spans many
    # cross-shard getMore round-trips while the CDS reload happens mid-stream.
    sample_config = SampleDataAndIndexConfig(extra_doc_count=50_000)

    def admin_tester(self, namespace: str):
        return sharded_search_tester(MDBS_NAME, namespace, MDB.admin_user_name, MDB.admin_user_password)

    def user_tester(self, namespace: str):
        return sharded_search_tester(MDBS_NAME, namespace, MDB.user_name, MDB.user_password)


class TestSearchCDSHotReload:
    """Change the circuit breaker on the CR mid-cursor; the CDS reload must not break streams."""

    @fixture(scope="module")
    def search_tools_pod(self, namespace: str, custom_mdb_version: str) -> mongodb_tools_pod.ToolsPod:
        return get_tools_pod(namespace, custom_mdb_version)

    def test_cursor_survives_cds_hot_reload(
        self,
        namespace: str,
        search_tools_pod: mongodb_tools_pod.ToolsPod,
    ):
        tool = _user_tool(namespace)
        mdbs = _load_mdbs(namespace)
        _wait_for_search_serving(tool)

        # Open paging cursor, read pre-reload pages
        cursor = tool.paging_cursor_open(batch_size=10)
        try:
            pre_pages = tool.paging_cursor_read_pages(cursor, pages=3, interval_seconds=0.5, batch_size=10)
            assert all(p.success for p in pre_pages), f"pre-reload pages should all succeed: {pre_pages}"
            logger.info(f"Pre-reload: {len(pre_pages)} pages read successfully")

            # Record envoy pod identity before the reload
            envoy_pod = _get_envoy_pod(namespace, mdbs.name)
            pre_pod_name = envoy_pod.metadata.name
            pre_restart_count = _get_envoy_restart_count(envoy_pod)
            envoy_pod_ip = envoy_pod.status.pod_ip

            initial_cds_success = _get_envoy_stat(search_tools_pod, envoy_pod_ip, "cluster_manager.cds.update_success")
            initial_cds_rejected = _get_envoy_stat(
                search_tools_pod, envoy_pod_ip, "cluster_manager.cds.update_rejected"
            )
            # Differ from the live limit so a rerun against the same CR still changes the CDS.
            target = max(_get_live_max_connections(search_tools_pod, envoy_pod_ip)) + 1

            # Start background availability tester — continuously reads pages
            # throughout the disruption window to catch any transient blips.
            with SearchAvailabilityBackgroundTester(tool, mode="paging") as bg:
                mdbs.load()
                mdbs["spec"]["clusters"][0]["loadBalancer"]["managed"]["circuitBreaker"] = {"maxConnections": target}
                logger.info(f"Setting circuitBreaker.maxConnections={target} on {mdbs.name}")
                mdbs.update()

                _wait_for_max_connections(
                    "mounted cds.json", lambda: _get_mounted_max_connections(namespace, pre_pod_name), target
                )
                _wait_for_max_connections(
                    "Envoy live clusters", lambda: _get_live_max_connections(search_tools_pod, envoy_pod_ip), target
                )
                cds_success = _get_envoy_stat(search_tools_pod, envoy_pod_ip, "cluster_manager.cds.update_success")
                cds_rejected = _get_envoy_stat(search_tools_pod, envoy_pod_ip, "cluster_manager.cds.update_rejected")
                assert cds_success > initial_cds_success, f"CDS update_success did not increase: {cds_success}"
                assert cds_rejected == initial_cds_rejected, f"Envoy rejected a CDS update: {cds_rejected}"

                # Verify envoy pod was NOT restarted or replaced
                post_pod = _get_envoy_pod(namespace, mdbs.name)
                assert (
                    post_pod.metadata.name == pre_pod_name
                ), f"envoy pod was replaced: {pre_pod_name} -> {post_pod.metadata.name}"
                post_restart_count = _get_envoy_restart_count(post_pod)
                assert (
                    post_restart_count == pre_restart_count
                ), f"envoy pod restarted: restart_count {pre_restart_count} -> {post_restart_count}"
                logger.info(f"Envoy pod {pre_pod_name} stable (no restart, no rollout)")

            # Assert background tester saw zero failures during the entire window
            bg_verdict = bg.verdict
            logger.info(f"Background tester verdict: {bg_verdict.as_dict()}")
            assert_no_outage(bg_verdict)

            # Read more pages from the original cursor — cursor should still work
            post_pages = tool.paging_cursor_read_pages(
                cursor, pages=50, interval_seconds=0.5, batch_size=10, first_page_index=len(pre_pages)
            )
            verdict = tool.verdict(post_pages)
            logger.info(f"Post-reload verdict: {verdict.as_dict()}")
            assert verdict.failed == 0, f"cursor broken after CDS reload: {verdict.as_dict()}"
            assert verdict.succeeded > 0, "expected successful pages after reload"
        finally:
            cursor.close()


def _wait_for_search_serving(tool: SearchConnectivityTool, timeout: float = 300.0) -> None:
    tool.wait_for_sentinel_indexed(timeout=timeout)


def _get_envoy_pod(namespace: str, search_name: str):
    """Return the first envoy pod object."""
    deployment_name = search_resource_names.lb_deployment_name(search_name)
    pods = KubernetesTester.read_pod_labels(namespace, label_selector=f"app={deployment_name}")
    assert pods.items, f"no envoy pods found with label app={deployment_name}"
    pod = pods.items[0]
    logger.info(f"Envoy pod: {pod.metadata.name} (IP: {pod.status.pod_ip})")
    return pod


def _get_envoy_restart_count(pod) -> int:
    """Sum of restart counts across all containers in the pod."""
    return sum(cs.restart_count for cs in (pod.status.container_statuses or []))


def _get_envoy_stat(tools_pod: mongodb_tools_pod.ToolsPod, envoy_pod_ip: str, name: str) -> int:
    """Read one counter from the Envoy admin /stats endpoint via the tools pod."""
    output = tools_pod.run_command(["wget", "-qO-", f"http://{envoy_pod_ip}:9901/stats?filter={name}"])
    for line in output.splitlines():
        if line.startswith(f"{name}:"):
            return int(line.split(":")[1].strip())
    return 0


def _get_live_max_connections(tools_pod: mongodb_tools_pod.ToolsPod, envoy_pod_ip: str) -> set[int]:
    """max_connections Envoy is enforcing for each mongot cluster, from the admin /clusters endpoint."""
    output = tools_pod.run_command(["wget", "-qO-", f"http://{envoy_pod_ip}:9901/clusters"])
    return {
        int(line.rsplit("::", 1)[1])
        for line in output.splitlines()
        if line.startswith("mongot_") and "::default_priority::max_connections::" in line
    }


def _get_mounted_max_connections(namespace: str, envoy_pod_name: str) -> set[int]:
    """max_connections values in the cds.json mounted in the Envoy pod."""
    output = KubernetesTester.run_command_in_pod_container(
        envoy_pod_name,
        namespace,
        ["grep", "-oE", '"max_connections": *[0-9]+', "/etc/envoy/cds.json"],
        container="envoy",
    )
    return {int(line.rsplit(":", 1)[1]) for line in output.splitlines() if line.strip()}


def _wait_for_max_connections(source: str, read: Callable[[], set[int]], expected: int, timeout: float = 180.0) -> None:
    def check():
        values = read()
        return values == {expected}, f"{source} max_connections: {values} (want {expected})"

    run_periodically(check, timeout=timeout, sleep_time=5, msg=f"{source} max_connections={expected}")
