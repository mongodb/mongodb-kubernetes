from pathlib import Path

import yaml
from wt_ctl.domains import kfp
from wt_ctl.domains.kfp import suffix_names
from wt_ctl.domains.network import worktree_params


def kubeconfig():
    return {
        "clusters": [{"name": "kind-kind", "cluster": {"server": "https://127.0.0.1:41234"}}],
        "users": [{"name": "kind-kind", "user": {}}],
        "contexts": [{"name": "kind-kind", "context": {"cluster": "kind-kind", "user": "kind-kind"}}],
        "current-context": "kind-kind",
    }


def test_every_name_gets_the_proxy_port_and_the_references_still_match():
    result = suffix_names(kubeconfig(), 8005)

    context = result["contexts"][0]
    assert result["clusters"][0]["name"] == context["context"]["cluster"] == "kind-kind-8005"
    assert result["users"][0]["name"] == context["context"]["user"] == "kind-kind-8005"
    assert context["name"] == result["current-context"] == "kind-kind-8005"


def test_the_input_kubeconfig_is_left_as_it_is():
    original = kubeconfig()

    suffix_names(original, 8005)

    assert original == kubeconfig()


def test_the_registrations_are_read_and_written_under_the_lock(pinned_worktree, held, tmp_path, monkeypatch):
    monkeypatch.setattr(Path, "home", lambda: tmp_path / "home")
    lock, calls, port = tmp_path / "home" / ".cache" / "wt-ctl" / "kfp.lock", [], worktree_params(3).port
    (pinned_worktree / ".generated" / "current.kubeconfig").write_text(yaml.safe_dump(kubeconfig()))
    other, own = suffix_names(kubeconfig(), 1), suffix_names(kubeconfig(), port)
    registered = {key: other[key] + own[key] for key in ("clusters", "users", "contexts")}

    def request(method, url, data=None):
        calls.append((method, held(lock)))
        return yaml.safe_dump(registered).encode()

    monkeypatch.setattr(kfp, "daemon_url", lambda: "http://kfp")
    monkeypatch.setattr(kfp, "inside_container", lambda: False)
    monkeypatch.setattr(kfp, "_request", request)

    kfp.register_worktree(pinned_worktree)
    assert kfp.unregister_worktree(pinned_worktree) == [f"kind-kind-{port}"]

    assert calls == [("PATCH", True), ("GET", True), ("PUT", True)]
