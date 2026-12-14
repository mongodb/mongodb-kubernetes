import pytest
from kubetester.kubetester import (
    get_configured_default_architecture,
    get_default_architecture,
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


def test_static_ga_internal_uses_operator_helm_value():
    config = {"operator.mdbDefaultArchitecture": "static-ga", "customEnvVars": "EXISTING=value"}

    resolved = with_static_ga_internal(config)

    assert resolved == {
        "operator.mdbDefaultArchitecture": "static",
        "operator.mdbStaticGAInternal": "true",
        "customEnvVars": "EXISTING=value",
    }
    assert config["operator.mdbDefaultArchitecture"] == "static-ga"
