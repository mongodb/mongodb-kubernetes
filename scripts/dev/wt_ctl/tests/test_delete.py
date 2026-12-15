import argparse
import shutil

import pytest
from wt_ctl import paths
from wt_ctl.delete import delete
from wt_ctl.domains.network import worktree_params, write_pin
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


@pytest.fixture
def pinned_git_worktree(tmp_path, git):
    """The repository ``main`` and the pinned worktree ``wt`` of its branch ``wt``, with a read-only directory in
    the ignored ``bin/``, the way setup-envtest installs one."""
    git("init", "-q", "-b", "master", "main")
    (tmp_path / "main" / ".gitignore").write_text("bin/\n.devcontainer/.env\n")
    git("-C", "main", "add", ".gitignore")
    git("-C", "main", "commit", "-q", "-m", "init")
    git("-C", "main", "worktree", "add", "-q", "-b", "wt", str(tmp_path / "wt"))
    wt = tmp_path / "wt"
    write_pin(paths.devc_dir(wt) / ".env", worktree_params(3))
    read_only = wt / "bin" / "envtest" / "k8s" / "1.35.0-darwin-arm64"
    read_only.mkdir(parents=True)
    (read_only / "kube-apiserver").write_text("")
    read_only.chmod(0o555)
    refs = WorktreeRefs(tmp_path / "main", tmp_path / "main", "master")
    targets = dict(om=False, devcontainer=False, evg=False, clusters=False, worktree=True)
    return wt, refs, argparse.Namespace(branch="wt", all=False, force=False, **targets)


def test_a_worktree_with_a_read_only_directory_is_removed(pinned_git_worktree):
    wt, refs, args = pinned_git_worktree
    delete(Runner(), refs, args)
    assert not wt.exists()


def test_a_directory_left_over_from_a_failed_removal_is_named_and_not_removed(pinned_git_worktree):
    wt, refs, args = pinned_git_worktree
    shutil.rmtree(refs.main_repo_root / ".git" / "worktrees" / "wt")  # what a failed git worktree remove leaves
    with pytest.raises(WtCtlError, match=r"left over from a worktree removal that failed.*chmod -R u\+w"):
        delete(Runner(), refs, args)
    assert wt.is_dir()
