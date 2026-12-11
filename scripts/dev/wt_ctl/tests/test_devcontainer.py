import pytest
from wt_ctl.domains.devcontainer import DevcontainerDomain, own_volumes
from wt_ctl.errors import ExternalCommandFailed
from wt_ctl.runner import CmdResult


def test_own_volumes_keeps_the_worktree_volumes_and_leaves_the_shared_caches():
    labelled = [
        "a_devcontainer_venv",
        "a_devcontainer_dind-var-lib-docker-0abc",
        "mck-devcontainer-gomodcache",
    ]

    assert own_volumes("a_devcontainer", labelled) == ["a_devcontainer_venv", "a_devcontainer_dind-var-lib-docker-0abc"]


@pytest.mark.parametrize(
    "before,after,removed",
    [
        # A stopped container that was there before the failed up stays.
        ("c1", "c1", False),
        # A container that the failed up created and that exited at once goes.
        ("", "c2", True),
    ],
)
def test_a_failed_up_removes_only_a_container_that_it_created(tmp_path, before, after, removed):
    state, calls = before, []

    class Docker:
        def have(self, tool):
            return True

        def stream(self, argv, **kwargs):
            nonlocal state
            if argv[:2] == ["devcontainer", "up"]:
                state = after
                raise ExternalCommandFailed(argv, 1, "postCreateCommand failed")

        def run(self, argv, **kwargs):
            calls.append(argv)
            if "ps" in argv:  # the containers here are stopped, which only `ps -a` lists
                return CmdResult(0, state if "-aq" in argv else "", "")
            return CmdResult(0, "", "")

    with pytest.raises(ExternalCommandFailed):
        DevcontainerDomain(Docker(), tmp_path).prepare_and_up(tmp_path / "log")
    assert any("rm" in argv for argv in calls) == removed
