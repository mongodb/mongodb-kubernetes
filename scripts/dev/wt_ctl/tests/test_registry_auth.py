import base64
import json
import time
from pathlib import Path

from wt_ctl.domains.registry_auth import ECR_REGISTRIES, decode_ecr_expiry, ensure_store, read_auths, store_path


def ecr_auth(expiration):
    password = base64.b64encode(json.dumps({"payload": "x", "expiration": expiration}).encode()).decode()
    return base64.b64encode(f"AWS:{password}".encode()).decode()


def test_expiry_is_read_from_the_token():
    assert decode_ecr_expiry(ecr_auth(1_800_000_000)) == 1_800_000_000


def test_a_password_that_is_not_a_token_has_no_expiry():
    assert decode_ecr_expiry(base64.b64encode(b"user:plain-password").decode()) is None


def test_the_store_takes_only_the_ecr_tokens_of_the_users_docker_config(tmp_path, monkeypatch):
    fresh = {registry: {"auth": ecr_auth(time.time() + 12 * 3600)} for registry in ECR_REGISTRIES}
    other = {"https://index.docker.io/v1/": {"auth": base64.b64encode(b"user:expired").decode()}}
    (tmp_path / ".docker").mkdir()
    (tmp_path / ".docker" / "config.json").write_text(json.dumps({"auths": {**fresh, **other}}))
    monkeypatch.setattr(Path, "home", lambda: tmp_path)

    assert not ensure_store(None, tmp_path / "wt")

    assert read_auths(store_path(tmp_path / "wt")) == fresh
