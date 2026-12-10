import fcntl
import os

import pytest
from wt_ctl import paths
from wt_ctl.domains.network import worktree_params, write_pin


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
