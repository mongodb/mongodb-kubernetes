import json
from pathlib import Path

import pytest
from wt_ctl.domains.evg import EvgDomain, host_lock, parse_hosts, pick_host
from wt_ctl.errors import ExternalCommandFailed, WtCtlError
from wt_ctl.runner import CmdResult

HOSTS = [
    {"id": "i-0aaa", "name": "it-d", "status": "terminated", "host_name": "old.example.com"},
    {"id": "i-0bbb", "name": "it-d", "status": "running", "host_name": "new.example.com"},
]


def test_a_running_host_is_picked_over_a_terminated_one_of_the_same_name():
    assert pick_host(HOSTS, "it-d")["id"] == "i-0bbb"


def test_a_host_that_only_exists_terminated_is_not_picked():
    assert pick_host(HOSTS[:1], "it-d") is None


def test_the_status_line_before_the_json_is_skipped():
    assert parse_hosts("Evergreen is slow today\n" + json.dumps(HOSTS)) == HOSTS


def test_output_without_a_json_list_is_an_error():
    with pytest.raises(WtCtlError, match="JSON list"):
        parse_hosts("login required")


def fail(*args):
    raise WtCtlError("no")


def test_an_unreadable_tag_is_decided_by_the_legacy_marker_or_is_an_error(monkeypatch):
    domain = EvgDomain(None)
    monkeypatch.setattr(domain, "spawned_by_wtctl", fail)
    assert domain.owns(HOSTS[1], "LEGACY=1")
    with pytest.raises(WtCtlError, match="cannot tell"):
        domain.owns(HOSTS[1], "")


@pytest.mark.parametrize("status", ["Terminated", "quarantined", "decommissioned", "running", None])
def test_a_failed_terminate_is_fine_only_when_evergreen_reports_the_host_terminated(monkeypatch, status):
    domain = EvgDomain(None)
    monkeypatch.setattr(domain, "terminate", fail)
    monkeypatch.setattr(domain, "host_field", fail if status is None else lambda host_id, field: status)
    if status == "Terminated":
        domain.end_host("it-d", "i-0bbb")
    else:
        with pytest.raises(WtCtlError, match="terminate --host i-0bbb"):
            domain.end_host("it-d", "i-0bbb")


@pytest.mark.parametrize("spawned,fails", [("i-0bbb", False), (None, False), ("i-0bbb", True)])
def test_a_host_that_does_not_run_is_terminated_by_id_only_when_this_create_spawned_it(monkeypatch, spawned, fails):
    domain, ended = EvgDomain(None), []

    def wait_for(what, find, timeout_s):
        find([{**HOSTS[1], "status": "starting"}])
        raise WtCtlError("timed out after 600s")

    monkeypatch.setattr(domain, "find", lambda name: None if spawned else HOSTS[1])
    monkeypatch.setattr(domain, "spawn", lambda *args: spawned)
    monkeypatch.setattr(domain, "wait_for", wait_for)
    monkeypatch.setattr(domain, "terminate", fail if fails else ended.append)
    with pytest.raises(WtCtlError) as error:
        domain.prepare_host(None, "it-d", "distro", "region", 24)
    assert ended == ([spawned] if spawned and not fails else [])
    assert "last known status of host it-d: starting" in str(error.value)
    assert (f"terminate --host {spawned}" in str(error.value)) == fails


class SshFails:
    def run(self, argv, **kwargs):
        raise ExternalCommandFailed(argv, 255, "ssh: connect to host new.example.com port 22: Connection refused")


def test_a_host_that_the_leave_cannot_reach_stops_the_delete_and_a_gone_host_does_not(pinned_worktree, monkeypatch):
    domain = EvgDomain(SshFails())
    monkeypatch.setattr(domain, "find", lambda name: HOSTS[1])
    with pytest.raises(WtCtlError, match="run delete again.*terminate --host i-0bbb"):
        domain.leave(pinned_worktree)

    monkeypatch.setattr(domain, "find", lambda name: None)
    domain.leave(pinned_worktree)


def test_a_create_makes_its_directory_and_a_leave_counts_and_terminates_under_the_lock_of_the_host(
    pinned_worktree, held, tmp_path, monkeypatch
):
    monkeypatch.setattr(Path, "home", lambda: tmp_path / "home")
    lock, calls = host_lock("it-d"), []

    class Host:
        def run(self, argv, **kwargs):
            calls.append((argv[-1].split(";")[0], held(lock)))
            return CmdResult(0, "REMAINING=0\n", "")

    domain = EvgDomain(Host())
    monkeypatch.setattr(domain, "hosts", lambda: HOSTS)
    monkeypatch.setattr(domain, "authorize", lambda wt, address, command: calls.append((command, held(lock))))
    monkeypatch.setattr(domain, "spawned_by_wtctl", lambda host_id: True)
    monkeypatch.setattr(domain, "terminate", lambda host_id: calls.append((f"terminate {host_id}", held(lock))))

    domain.prepare_host(pinned_worktree, "it-d", "distro", "region", 24)
    domain.leave(pinned_worktree)

    assert calls == [
        ("true", False),
        ("mkdir -p /home/ubuntu/devc3", True),
        ("kind=/home/ubuntu/devc3/mongodb-kubernetes/bin/kind", False),
        ("rm -rf /home/ubuntu/devc3", True),
        ("terminate i-0bbb", True),
    ]

    lists = iter([HOSTS, HOSTS, HOSTS[:1]])
    monkeypatch.setattr(domain, "hosts", lambda: next(lists))
    with pytest.raises(WtCtlError, match="host it-d ended while this create moved onto it.*run create again"):
        domain.prepare_host(pinned_worktree, "it-d", "distro", "region", 24)
