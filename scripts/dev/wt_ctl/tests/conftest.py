import fcntl
import os

import pytest
from wt_ctl import paths
from wt_ctl.domains.network import worktree_params, write_pin
from wt_ctl.runner import Runner


@pytest.fixture
def held():
    """Whether a lock file is held, as another process would see it."""

    def check(lock):
        fd = os.open(lock, os.O_RDWR | os.O_CREAT)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return False
        except BlockingIOError:
            return True
        finally:
            os.close(fd)

    return check


@pytest.fixture
def pinned_worktree(tmp_path):
    """A worktree with index 3 on the Evergreen host it-d."""
    write_pin(paths.devc_dir(tmp_path) / ".env", worktree_params(3))
    (tmp_path / ".generated").mkdir()
    (tmp_path / ".generated" / ".current-evg-host").write_text("it-d")
    return tmp_path


@pytest.fixture(autouse=True)
def no_inherited_git_env(monkeypatch):
    """Drop the GIT_* variables that a git hook or ``git rebase --exec`` exports, such as GIT_DIR, GIT_WORK_TREE and
    GIT_INDEX_FILE. With them, a test's ``git init`` or ``git -C`` acts on the repository that runs the tests."""
    for name in [n for n in os.environ if n.startswith("GIT_")]:
        monkeypatch.delenv(name)


@pytest.fixture
def git(tmp_path):
    """git in ``tmp_path``, with an identity to commit with. Returns the stripped stdout."""

    def run(*args):
        return Runner().run(["git", "-c", "user.name=t", "-c", "user.email=t@t", *args], cwd=tmp_path).stdout.strip()

    return run
