from unittest.mock import MagicMock, Mock

import pytest
from kubernetes.client.rest import ApiException
from kubetester.kubetester import KubernetesTester
from kubetester.mongodb_proxy import wait_for_proxies, wait_for_sharded_proxies
from kubetester.multicluster_client import MultiClusterClient


def test_sharded_proxy_check_uses_each_member_client(monkeypatch):
    clients = [
        MultiClusterClient(object(), "member-0", 0),
        MultiClusterClient(object(), "member-1", 1),
    ]
    mdb = MagicMock()
    mdb.__getitem__.return_value = {"shardCount": 1}
    mdb.shard_members_in_cluster.side_effect = lambda name: {"member-0": 1, "member-1": 2}[name]
    mdb.config_srv_members_in_cluster.return_value = 1
    mdb.mongos_members_in_cluster.return_value = 1
    mdb.shard_pod_name.side_effect = lambda shard, member, cluster: f"shard-{cluster}-{member}"
    mdb.config_srv_pod_name.side_effect = lambda member, cluster: f"config-{cluster}-{member}"
    mdb.mongos_pod_name.side_effect = lambda member, cluster: f"mongos-{cluster}-{member}"
    run = Mock(return_value='{"state": "running", "role": "main"}\n200')
    monkeypatch.setattr(KubernetesTester, "run_command_in_pod_container", run)

    wait_for_sharded_proxies(mdb, "namespace", clients)

    assert {(call.args[0], call.kwargs["api_client"]) for call in run.call_args_list} == {
        ("shard-0-0", clients[0].api_client),
        ("config-0-0", clients[0].api_client),
        ("mongos-0-0", clients[0].api_client),
        ("shard-1-0", clients[1].api_client),
        ("shard-1-1", clients[1].api_client),
        ("config-1-0", clients[1].api_client),
        ("mongos-1-0", clients[1].api_client),
    }


@pytest.mark.parametrize(
    "payload, reason",
    [('{"state": "starting", "role": "main"}', "starting"), ('{"state": "running", "role": "ephemeral"}', "ephemeral")],
)
def test_proxy_wait_names_the_pod_that_is_not_ready(monkeypatch, payload, reason):
    now = 0

    def advance(_seconds):
        nonlocal now
        now += 600_000

    monkeypatch.setattr(KubernetesTester, "run_command_in_pod_container", Mock(return_value=f"{payload}\n200"))
    monkeypatch.setattr("kubetester.kubetester.time.sleep", advance)
    monkeypatch.setattr("kubetester.kubetester.current_milliseconds", lambda: now)

    with pytest.raises(AssertionError, match=f"pod-0.*{reason}"):
        wait_for_proxies("namespace", [("pod-0", None)])


@pytest.mark.parametrize("first_response", ["socket unavailable\n000", ApiException(status=404)])
def test_proxy_wait_retries_transient_query_failures(monkeypatch, first_response):
    run = Mock(side_effect=[first_response, '{"state": "running", "role": "main"}\n200'])
    monkeypatch.setattr(KubernetesTester, "run_command_in_pod_container", run)
    monkeypatch.setattr("kubetester.kubetester.time.sleep", lambda _: None)

    wait_for_proxies("namespace", [("pod-0", None)])

    assert run.call_count == 2
