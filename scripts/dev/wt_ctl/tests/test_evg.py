import json
import stat
import time
from pathlib import Path

import pytest
from wt_ctl.domains.evg import (
    SPAWN_LOCK,
    EvgDomain,
    address_pin,
    host_at,
    host_lock,
    host_state,
    known_hosts,
    parse_hosts,
    pick_host,
    spawn_lock,
)
from wt_ctl.errors import ExternalCommandFailed, WtCtlError
from wt_ctl.paths import user_state_dir
from wt_ctl.runner import CmdResult

HOSTS = [
    {"id": "i-0aaa", "name": "it-d", "status": "terminated", "host_name": "old.example.com"},
    {"id": "i-0bbb", "name": "it-d", "status": "running", "host_name": "new.example.com"},
]


def test_a_running_host_is_picked_over_a_terminated_one_of_the_same_name():
    assert pick_host(HOSTS, "it-d")["id"] == "i-0bbb"
    # A pinned address that no live host has means the worktree's host is gone, whatever else has the name.
    assert pick_host(HOSTS, "it-d", "old.example.com")["id"] == "i-0bbb"
    assert host_state(host_at(HOSTS, "it-d", "old.example.com")) == "GONE"
    assert host_state(host_at(HOSTS, "it-d", "")) == "running"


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


def test_a_spawn_holds_the_lock_of_its_name_until_evergreen_lists_the_host_by_it_but_not_the_shared_lock(
    held, tmp_path, monkeypatch
):
    monkeypatch.setattr(Path, "home", lambda: tmp_path / "home")
    monkeypatch.setattr(time, "sleep", lambda s: None)
    monkeypatch.setenv("MCK_DEVC_EVG_KEY_NAME", "evg-host")
    hosts, calls, names = [], [], None

    class Evergreen:
        def have(self, tool):
            return True

        def run(self, argv, **kwargs):
            nonlocal names
            verb = " ".join(argv[1:3])
            if argv[2] == "modify":
                verb += " " + argv[5]
            calls.append((verb, held(spawn_lock("it-d")), held(user_state_dir() / SPAWN_LOCK)))
            if verb == "host create":
                hosts.append({"id": "i-0ddd", "name": "evg-ubuntu-1", "status": "starting"})
            elif verb == "host modify --name":
                # Evergreen renames in a job of its own: the list shows the name only on the third read.
                names = iter(["evg-ubuntu-1", "evg-ubuntu-1"])
            elif verb == "host list" and names is not None:
                hosts[0]["name"] = next(names, "it-d")
            return CmdResult(0, json.dumps(hosts), "")

    domain = EvgDomain(Evergreen())
    assert domain.spawn("it-d", "distro", "region", 30) == "i-0ddd"
    first = len(calls)
    assert domain.spawn("it-d", "distro", "region", 30) is None
    verbs = [verb for verb, _, _ in calls]
    assert verbs.count("host create") == 1 and verbs[first:] == ["host list"]
    # Extended before it gets the name that other creates join it by.
    assert [v for v in verbs if v.startswith("host modify")] == ["host modify --extend", "host modify --name"]
    assert all(name_held for _, name_held, _ in calls)
    # A spawn of another name takes only the shared lock, which the wait for the rename does not hold.
    assert not any(shared for _, _, shared in calls[verbs.index("host modify --extend") :])


@pytest.mark.parametrize("spawned,fails", [("i-0bbb", False), (None, False), ("i-0bbb", True)])
def test_a_host_that_does_not_run_is_terminated_by_id_only_when_this_create_spawned_it(
    tmp_path, monkeypatch, spawned, fails
):
    domain, ended = EvgDomain(None), []

    def wait_for(what, find, timeout_s):
        find([{**HOSTS[1], "status": "starting"}])
        raise WtCtlError("timed out after 600s")

    monkeypatch.setattr(domain, "find", lambda name: None if spawned else HOSTS[1])
    monkeypatch.setattr(domain, "spawn", lambda *args: spawned)
    monkeypatch.setattr(domain, "wait_for", wait_for)
    monkeypatch.setattr(domain, "terminate", fail if fails else ended.append)
    with pytest.raises(WtCtlError) as error:
        domain.prepare_host(tmp_path, "it-d", "distro", "region", 24)
    assert ended == ([spawned] if spawned and not fails else [])
    assert "last known status of host it-d: starting" in str(error.value)
    assert (f"terminate --host {spawned}" in str(error.value)) == fails


class SshFails:
    def run(self, argv, **kwargs):
        if argv[0] == "ssh-keygen":
            return CmdResult(0, "", "")
        raise ExternalCommandFailed(argv, 255, "ssh: connect to host new.example.com port 22: Connection refused")


def test_a_host_that_the_leave_cannot_reach_stops_the_delete_and_a_gone_host_does_not(
    pinned_worktree, monkeypatch, capsys
):
    domain = EvgDomain(SshFails())
    monkeypatch.setattr(domain, "hosts", lambda: [HOSTS[1]])
    with pytest.raises(WtCtlError, match="run delete again.*terminate --host i-0bbb"):
        domain.leave(pinned_worktree)

    monkeypatch.setattr(domain, "hosts", lambda: [{**HOSTS[1], "status": "starting"}])
    with pytest.raises(WtCtlError, match="it-d is starting.*wait until .* shows it running, then run delete again"):
        domain.leave(pinned_worktree)

    monkeypatch.setattr(domain, "hosts", lambda: [])
    domain.leave(pinned_worktree)

    # The pinned host is gone and another create's replacement has the name: no ssh to it, and it is named.
    address_pin(pinned_worktree).write_text("old.example.com")
    monkeypatch.setattr(domain, "hosts", lambda: HOSTS)
    domain.leave(pinned_worktree)
    assert "terminate --host i-0bbb" in capsys.readouterr().err


def test_a_create_makes_its_directory_and_a_leave_counts_and_terminates_under_the_lock_of_the_host(
    pinned_worktree, held, tmp_path, monkeypatch
):
    monkeypatch.setattr(Path, "home", lambda: tmp_path / "home")
    lock, calls, scripts = host_lock("it-d"), [], []

    class Host:
        def run(self, argv, **kwargs):
            if argv[0] == "ssh-keygen":
                found = known_hosts(pinned_worktree).is_file() and argv[2] in known_hosts(pinned_worktree).read_text()
                return CmdResult(0 if found else 1, "", "")
            if argv[0] == "ssh-keyscan":
                calls.append((f"ssh-keyscan {argv[-1]}", held(lock)))
                return CmdResult(0, f"{argv[-1]} ssh-ed25519 KEY\n", "")
            calls.append((argv[-1].split(";")[0], held(lock)))
            scripts.append(argv[-1])
            return CmdResult(0, "REMAINING=0\n", "")

    domain = EvgDomain(Host())
    # A live host of the same name listed first: the worktree's pinned address picks its own.
    twin = {"id": "i-0ccc", "name": "it-d", "status": "running", "host_name": "twin.example.com"}
    monkeypatch.setattr(domain, "hosts", lambda: [twin, *HOSTS])
    # Records no key, as a create interrupted before it got there: the leave records it before its first ssh.
    monkeypatch.setattr(domain, "authorize", lambda wt, address, command: calls.append((command, held(lock))))
    monkeypatch.setattr(domain, "spawned_by_wtctl", lambda host_id: True)
    monkeypatch.setattr(domain, "terminate", lambda host_id: calls.append((f"terminate {host_id}", held(lock))))
    address_pin(pinned_worktree).write_text("new.example.com")

    domain.prepare_host(pinned_worktree, "it-d", "distro", "region", 24)
    domain.leave(pinned_worktree)

    assert calls == [
        ("true", False),
        ("mkdir -p /home/ubuntu/devc3", True),
        ("ssh-keyscan new.example.com", False),
        ("kind=/home/ubuntu/devc3/mongodb-kubernetes/bin/kind", False),
        ("rm -rf /home/ubuntu/devc3", True),
        ("terminate i-0bbb", True),
    ]
    # kind deletes with the worktree's own kubeconfig: the lock of a shared one fails parallel deletes on the host.
    assert "export KUBECONFIG=/home/ubuntu/devc3/mongodb-kubernetes/.generated/current.kubeconfig;" in scripts[-2]

    lists = iter([HOSTS, HOSTS, HOSTS[:1]])
    monkeypatch.setattr(domain, "hosts", lambda: next(lists))
    with pytest.raises(WtCtlError, match="host it-d ended while this create moved onto it.*run create again"):
        domain.prepare_host(pinned_worktree, "it-d", "distro", "region", 24)


def test_a_reused_address_gets_the_new_host_key_in_the_worktree_file_and_the_users_file_is_untouched(
    tmp_path, monkeypatch
):
    address = "ec2-1-2-3-4.compute.amazonaws.com"
    old, new = (f"{address} ssh-ed25519 {key}\n" for key in ("OLD", "NEW"))
    known, users = known_hosts(tmp_path), tmp_path / "home" / ".ssh" / "known_hosts"
    for f in (known, users):
        f.parent.mkdir(parents=True)
        f.write_text(old)
    known.chmod(0o600)
    calls = []

    class Host:
        def run(self, argv, **kwargs):
            calls.append(argv[0])
            if argv[0] == "ssh-keyscan":
                return CmdResult(0, new, "")
            if calls.count("ssh") == 1:
                return CmdResult(255, "", "ssh: connect to host port 22: Connection refused")
            return (
                CmdResult(0, "", "")
                if known.read_text() == new
                else CmdResult(255, "", "Host key verification failed.")
            )

    monkeypatch.setattr(Path, "home", lambda: tmp_path / "home")
    monkeypatch.setattr(time, "sleep", lambda s: None)
    EvgDomain(Host()).authorize(tmp_path, address, "true")

    assert calls == ["ssh-keyscan", "ssh", "ssh"]
    assert known.read_text() == new and stat.S_IMODE(known.stat().st_mode) == 0o600
    assert users.read_text() == old
