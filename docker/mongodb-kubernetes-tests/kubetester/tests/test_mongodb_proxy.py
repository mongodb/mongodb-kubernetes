from types import SimpleNamespace

from kubetester.kubetester import KubernetesTester
from kubetester.mongodb_proxy import query_proxy
from tests.shardedcluster import sharded_cluster_migration as migration


def test_query_proxy_uses_supplied_cluster_client(monkeypatch):
    api_client = object()
    received = {}

    def run_command(pod_name, namespace, cmd, container, api_client=None):
        received["api_client"] = api_client
        return '{"state": "running"}\n200'

    monkeypatch.setattr(KubernetesTester, "run_command_in_pod_container", staticmethod(run_command))

    assert query_proxy("pod-0", "namespace", api_client=api_client) == {"state": "running"}
    assert received["api_client"] is api_client


def test_sharded_proxy_check_uses_each_member_client(monkeypatch):
    clients = [
        SimpleNamespace(cluster_index=index, cluster_name=f"member-{index}", api_client=object())
        for index in range(2)
    ]
    received = []

    class FakeMongoDB:
        name = "mdb"
        namespace = "namespace"

        def __getitem__(self, key):
            assert key == "spec"
            return {"shardCount": 1}

        def shard_members_in_cluster(self, cluster_name):
            return 1

        def config_srv_members_in_cluster(self, cluster_name):
            return 1

        def shard_pod_name(self, shard_idx, member_idx, cluster_idx):
            return f"shard-{cluster_idx}"

        def config_srv_pod_name(self, member_idx, cluster_idx):
            return f"config-{cluster_idx}"

    monkeypatch.setattr(migration, "get_member_cluster_clients_using_cluster_mapping", lambda *_args: clients)

    def record_query(pod, namespace, api_client=None):
        received.append((pod, api_client))
        return {"state": "running"}

    monkeypatch.setattr(migration, "query_proxy", record_query)
    monkeypatch.setattr(migration, "wait_until", lambda _description, check: check())

    migration._assert_proxies_serve_mongod(FakeMongoDB(), "namespace")

    assert received == [
        ("shard-0", clients[0].api_client),
        ("config-0", clients[0].api_client),
        ("shard-1", clients[1].api_client),
        ("config-1", clients[1].api_client),
    ]
