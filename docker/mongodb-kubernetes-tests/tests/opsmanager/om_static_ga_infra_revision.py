from kubetester.mongodb import MongoDB
from kubetester.opsmanager import MongoDBOpsManager
from kubetester.phase import Phase
from pytest import fixture, mark
from tests.opsmanager.static_ga_rollout import (
    REPLICA_SET_NAME,
    ReplicaSetRolloutSampler,
    assert_custom_agent_url_configured,
    assert_infra_revisions_match,
    assert_on_delete_update_strategy,
    assert_replica_set_election_order,
    assert_rollout_handshake,
    build_ops_manager,
    build_static_ga_replica_set,
    read_replica_set_baseline,
    wait_for_execution_steps,
    wait_for_rollout,
)


@fixture(scope="module")
def ops_manager(namespace: str, custom_appdb_version: str) -> MongoDBOpsManager:
    return build_ops_manager(namespace, custom_appdb_version)


@fixture(scope="module", autouse=True)
def custom_agent_url_configured(namespace: str):
    assert_custom_agent_url_configured(namespace)


@fixture(scope="module")
def replica_set(ops_manager: MongoDBOpsManager, namespace: str, custom_mdb_version: str) -> MongoDB:
    return build_static_ga_replica_set(ops_manager, namespace, custom_mdb_version)


@mark.e2e_om_static_ga_infra_revision
def test_create_om(ops_manager: MongoDBOpsManager):
    ops_manager.update()
    ops_manager.om_status().assert_reaches_phase(Phase.Running, timeout=900)


@mark.e2e_om_static_ga_infra_revision
def test_replica_set_reaches_running_phase(replica_set: MongoDB):
    replica_set.update()
    wait_for_execution_steps(replica_set)
    replica_set.assert_reaches_phase(Phase.Running, timeout=600, ignore_errors=True)


@mark.e2e_om_static_ga_infra_revision
def test_statefulset_uses_on_delete_update_strategy(replica_set: MongoDB):
    assert_on_delete_update_strategy(replica_set)


@mark.e2e_om_static_ga_infra_revision
def test_infra_revision_matches_desired_infra_revision(replica_set: MongoDB):
    assert_infra_revisions_match(replica_set, [REPLICA_SET_NAME])


@mark.e2e_om_static_ga_infra_revision
def test_desired_infra_revision_follows_template_change(replica_set: MongoDB):
    """Rolls the members onto a new revision one at a time, primary last, with at most one election.

    Needs an agent implementing the WaitNodeReplacement replacement handshake. The operator takes the agent version
    from --param mdb_custom_agent_url=<agent tarball URL> and pulls the mongodb-agent image of that version, which
    the manual_release_specific_agent patch variant builds from the same tarball.
    """
    baseline = read_replica_set_baseline(replica_set)

    # An agent container env var change is enough to produce a new StatefulSet revision.
    replica_set.load()
    replica_set["spec"].setdefault("agent", {}).setdefault("readinessProbe", {})["environmentVariables"] = {
        "LOG_FILE_PATH": "/var/log/mongodb-mms-automation/static-ga-readiness.log"
    }
    replica_set.update()

    sampler = wait_for_rollout(ReplicaSetRolloutSampler(replica_set, baseline))
    assert_rollout_handshake(replica_set, baseline, sampler)
    assert_replica_set_election_order(replica_set, baseline)
