import argparse

import pytest
from wt_ctl.delete import delete
from wt_ctl.errors import WtCtlError
from wt_ctl.paths import WorktreeRefs
from wt_ctl.runner import Runner


class OnlyListsWorktrees(Runner):
    def run(self, argv, **kwargs):
        assert argv[0] == "git" and argv[-2:] == ["list", "--porcelain"], argv
        return super().run(argv, **kwargs)

    def stream(self, argv, **kwargs):
        raise AssertionError(argv)


def test_a_worktree_that_is_gone_is_already_deleted_and_one_without_a_pin_is_an_error(tmp_path, capsys):
    main = tmp_path / "main"
    main.mkdir()
    Runner().run(["git", "init", "-q"], cwd=main)
    refs = WorktreeRefs(main, main, "master")
    targets = dict(om=False, devcontainer=False, evg=False, clusters=False, worktree=False)

    delete(OnlyListsWorktrees(), refs, argparse.Namespace(branch="gone", all=True, force=False, **targets))
    assert "already deleted" in capsys.readouterr().err

    (tmp_path / "unpinned").mkdir()
    with pytest.raises(WtCtlError, match="not a worktree created by wt-ctl"):
        delete(OnlyListsWorktrees(), refs, argparse.Namespace(branch="unpinned", all=True, force=False, **targets))
