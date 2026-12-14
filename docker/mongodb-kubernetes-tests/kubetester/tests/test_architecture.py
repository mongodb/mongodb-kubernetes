import pytest
from kubetester.kubetester import (
    get_configured_default_architecture,
    get_default_architecture,
    released_agent_config,
    with_static_ga_internal,
)


@pytest.mark.parametrize(
    "configured,internal,expected",
    [
        ("static", "false", "static"),
        ("static", "true", "static-ga"),
        ("non-static", "true", "non-static"),
        ("static-ga", "false", "static-ga"),
    ],
)
def test_default_architecture_resolves_internal_switch(monkeypatch, configured, internal, expected):
    monkeypatch.setenv("MDB_DEFAULT_ARCHITECTURE", configured)
    monkeypatch.setenv("MDB_STATIC_GA_INTERNAL", internal)

    assert get_configured_default_architecture() == configured
    assert get_default_architecture() == expected


def test_static_ga_internal_uses_custom_environment():
    config = {"operator.mdbDefaultArchitecture": "static-ga", "customEnvVars": "EXISTING=value"}

    resolved = with_static_ga_internal(config)

    assert resolved == {
        "operator.mdbDefaultArchitecture": "static",
        "customEnvVars": r"EXISTING=value\&MDB_STATIC_GA_INTERNAL=true",
    }
    assert config["operator.mdbDefaultArchitecture"] == "static-ga"


@pytest.mark.parametrize("architecture", ["static", "static-ga"])
def test_released_agent_config_uses_legacy_static(architecture):
    config = {
        "agent.customAgentUrl": "https://example.com/agent.tgz",
        "operator.mdbDefaultArchitecture": architecture,
        "customEnvVars": r"EXISTING=value\&MDB_STATIC_GA_INTERNAL=true",
    }

    resolved = released_agent_config(config)

    assert resolved == {
        "agent.customAgentUrl": "",
        "operator.mdbDefaultArchitecture": "static",
        "customEnvVars": r"EXISTING=value\&MDB_STATIC_GA_INTERNAL=false",
    }
