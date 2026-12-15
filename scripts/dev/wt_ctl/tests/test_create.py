from pathlib import Path
from types import SimpleNamespace

import pytest
from wt_ctl import cli, create
from wt_ctl.create import DEFAULT_MULTI_CONTEXT, DEFAULT_SINGLE_CONTEXT, Create, resolve_topology
from wt_ctl.errors import ExternalCommandFailed, WtCtlError
from wt_ctl.runner import CmdResult


def test_single_cluster_flag_with_a_multi_cluster_context_switches_to_the_default_single_context():
    assert resolve_topology(explicit=False, context=None, context_is_multi=True, recorded=None) == (
        False,
        DEFAULT_SINGLE_CONTEXT,
    )


def test_recorded_multi_cluster_topology_is_kept_without_a_flag():
    assert resolve_topology(explicit=None, context=None, context_is_multi=True, recorded=True) == (True, None)


def test_a_worktree_without_any_choice_is_multi_cluster():
    assert resolve_topology(explicit=None, context=None, context_is_multi=False, recorded=None) == (
        True,
        DEFAULT_MULTI_CONTEXT,
    )


def test_flag_and_context_of_the_other_topology_are_refused():
    with pytest.raises(WtCtlError, match="--single-cluster"):
        resolve_topology(explicit=False, context="e2e_multi_cluster_kind", context_is_multi=True, recorded=None)


def test_an_operator_that_does_not_start_fails_the_create(tmp_path):
    class Devcontainer:
        def bash(self, script, log):
            raise ExternalCommandFailed(["bash", "-c", script], 1, "panic: no kubeconfig")

    create = Create.__new__(Create)
    create.wt = tmp_path
    with pytest.raises(WtCtlError, match="the operator did not start: .* has why"):
        create.start_operator(Devcontainer())


def test_create_on_a_detached_head_needs_a_branch_name(tmp_path, git, monkeypatch, capsys):
    git("init", "-q")
    git("commit", "-q", "--allow-empty", "-m", "c")
    git("checkout", "-q", "--detach")
    monkeypatch.chdir(tmp_path)
    created = []
    monkeypatch.setattr(cli, "Create", lambda runner, refs, args: SimpleNamespace(run=lambda: created.append(args)))

    assert cli.main(["--quiet", "create"]) == 1
    assert not created
    assert "detached HEAD: pass a branch name" in capsys.readouterr().err


@pytest.mark.parametrize("adopt", [True, False])
def test_create_runs_the_worktree_scripts_of_its_own_checkout(tmp_path, adopt):
    """The checkout it copies from, the main one when ``create`` runs inside the worktree, may have older scripts."""
    source = tmp_path / "source"
    (source / "scripts" / "dev" / "contexts").mkdir(parents=True)
    (source / "scripts" / "dev" / "contexts" / "private-context").write_text("")
    (source / ".generated").mkdir()
    (source / ".generated" / ".current_context").write_text("root-context")
    wt = tmp_path / "wt"
    calls = []
    c = Create.__new__(Create)
    c.runner = SimpleNamespace(stream=lambda argv, **kwargs: calls.append((argv, kwargs)))
    c.refs = SimpleNamespace(main_repo_root=source)
    c.args = SimpleNamespace(branch="b")
    c.env = {}
    c.wt = wt
    c.host = wt if adopt else source
    if adopt:
        wt.mkdir()

    c.create_worktree()

    scripts = Path(create.__file__).resolve().parent.parent
    expected = (
        [str(scripts / "init_worktree.sh"), str(wt), str(source)]
        if adopt
        else [str(scripts / "create_worktree.sh"), "b"]
    )
    [(argv, kwargs)] = calls
    assert argv == expected
    assert kwargs["cwd"] == source and kwargs["env"]["PROJECT_DIR"] == str(source)


@pytest.mark.parametrize("running", [True, False])
def test_a_running_container_gets_the_new_kubeconfig_sent_to_its_k8s_proxy(tmp_path, monkeypatch, capsys, running):
    """``devcontainer up`` skips ``post-start.sh``, which sends it, for a container that is already running."""
    calls = []

    class Devcontainer:
        def is_running(self):
            return running

        def prepare_and_up(self, log):
            calls.append("up")

        def switch_context(self, log):
            calls.append("switch")

        def register_k8s_proxy(self):
            calls.append("register")

    c = Create.__new__(Create)
    c.runner, c.wt, c.evg_name = None, tmp_path, ""
    monkeypatch.setattr(create, "copy_to_container", lambda *args: None)
    monkeypatch.setattr(create.sys, "platform", "darwin")
    c.start_devcontainer(Devcontainer())
    assert calls == (["up", "switch", "register"] if running else ["up"])

    class Docker:
        def run(self, argv, **kwargs):
            calls.append(" ".join(argv[:2]))
            if argv[1] == "exec":  # a failed registration is reported, not raised
                return CmdResult(1, "", "Error response from daemon: container c1 is restarting")
            return CmdResult(0, "c1" if running else "", "")

    calls.clear()
    capsys.readouterr()
    monkeypatch.setattr(cli, "Runner", Docker)
    monkeypatch.setattr(cli, "resolve_worktree", lambda runner: SimpleNamespace(worktree_root=tmp_path))
    monkeypatch.setattr(cli, "refresh_worktree", lambda runner, wt: calls.append("refresh"))
    assert cli.main(["--quiet", "kubeconfig", "refresh"]) == 0
    assert calls == ["refresh", "docker compose"] + (["docker exec"] if running else [])
    assert ("[wt-ctl] Error response from daemon: container c1 is restarting" in capsys.readouterr().err) == running
