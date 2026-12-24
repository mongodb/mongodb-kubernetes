import json
import logging
import os
import subprocess
import tempfile
import time
from http import HTTPStatus
from pathlib import Path
from typing import Any, Callable, Dict, Iterator, List, Optional

from dotenv import load_dotenv

if os.environ.get("PYTEST_OTEL_ENABLED", "true") == "false":
    # otel_plugin.py requires pytest-opentelemetry which is disabled via PYTEST_OTEL_ENABLED=false on s390x.
    # Exclude it from collection when OTel is disabled so pytest doesn't try to import it.
    # More info on collect_ignore pytest configuration https://docs.pytest.org/en/7.1.x/reference/reference.html#globalvar-collect_ignore
    collect_ignore = ["otel_plugin.py"]
else:
    # Importing otel_plugin.pytest_configure and otel_plugin.pytest_sessionstart hook is enough to configure OTEL plugin
    from tests.otel_plugin import pytest_configure, pytest_sessionstart  # noqa: F401


def _load_env_from_local_file_for_development():
    """Load environment variables from .generated/context.env for local development.
    Similar to operator's loadEnvFromLocalFileForDevelopment() - only loads if
    NAMESPACE env var is not already set (i.e., not running in CI/Evergreen).
    """
    # Path relative to this file: tests/conftest.py -> ../../../.. -> repo root
    env_file = Path(__file__).joinpath("..", "..", "..", "..", ".generated", "context.env").resolve()

    if not env_file.exists():
        return

    if os.environ.get("NAMESPACE"):
        print(f"NAMESPACE already set, skipping loading environment variables from {env_file}")
        return

    # The file of this side goes first: load_dotenv keeps the value a key already has.
    side = "devc" if Path("/.dockerenv").exists() else "host"
    load_dotenv(env_file.with_name(f"context.{side}.env"))
    load_dotenv(env_file)
    print(f"Loaded environment variables from file {env_file}")


_load_env_from_local_file_for_development()

logging.getLogger("kubernetes.client.rest").setLevel(logging.WARNING)

import kubernetes
import kubernetes.client.rest
import requests
from kubernetes import client, config
from kubetester import (
    create_or_update_configmap,
    delete_cluster_role,
    delete_cluster_role_binding,
    get_deployments,
    get_pod_when_ready,
    is_pod_ready,
    read_configmap,
    read_secret,
    update_configmap,
)
from kubetester.awss3client import AwsS3Client
from kubetester.helm import helm_chart_path_and_version, helm_install_from_chart, helm_repo_add
from kubetester.kubetester import (
    KubernetesTester,
)
from kubetester.kubetester import fixture as _fixture
from kubetester.kubetester import (
    kube_config_proxy_url,
    run_periodically,
    running_locally,
    wait_for_operator_pod_present,
    wait_for_operator_pod_restart,
    with_custom_env_var,
)
from kubetester.multicluster_client import MultiClusterClient
from kubetester.omtester import OMContext, OMTester
from kubetester.operator import Operator
from pymongo.errors import ServerSelectionTimeoutError
from pytest import fixture, hookimpl
from tests import test_logger
from tests.constants import (
    CLUSTER_HOST_MAPPING,
    KUBECONFIG_FILEPATH,
    LEGACY_CENTRAL_CLUSTER_NAME,
    LEGACY_DEPLOYMENT_STATE_VERSION,
    LEGACY_OPERATOR_CHART,
    LEGACY_OPERATOR_IMAGE_NAME,
    LEGACY_OPERATOR_NAME,
    MCK_HELM_CHART,
    MONITOR_APPDB_E2E_DEFAULT,
    MULTI_CLUSTER_CONFIG_DIR,
    MULTI_CLUSTER_OPERATOR_NAME,
    OFFICIAL_OPERATOR_IMAGE_NAME,
    OPERATOR_NAME,
)
from tests.multicluster import member_cluster_rbac_names, prepare_multi_cluster_namespaces

KubernetesTester.load_configuration()

from urllib3.util.retry import Retry

_K8S_RETRY = Retry(
    total=3,
    backoff_factor=1,
    status_forcelist=[500, 502, 503, 504],
)

_default_cfg = kubernetes.client.Configuration.get_default_copy()
_default_cfg.retries = _K8S_RETRY
kubernetes.client.Configuration.set_default(_default_cfg)

logger = test_logger.get_test_logger(__name__)


@fixture(scope="module")
def namespace() -> str:
    return get_namespace()


def get_namespace() -> str:
    return os.environ["NAMESPACE"]


@fixture(scope="module")
def version_id() -> str:
    return get_version_id()


def get_version_id():
    """
    Returns VERSION_ID if it has been defined, or "latest" otherwise.
    """
    if "OVERRIDE_VERSION_ID" in os.environ:
        return os.environ["OVERRIDE_VERSION_ID"]
    return os.environ.get("VERSION_ID", "latest")


@fixture(scope="module")
def operator_installation_config(namespace: str) -> dict[str, str]:
    return get_operator_installation_config(namespace)


def get_operator_installation_config(namespace):
    """Returns the ConfigMap containing configuration data for the Operator to be created.
    Created in the single_e2e.sh"""
    config = KubernetesTester.read_configmap(namespace, "operator-installation-config")
    with_custom_env_var(config, "OPS_MANAGER_MONITOR_APPDB", MONITOR_APPDB_E2E_DEFAULT)
    if os.getenv("OM_DEBUG_HTTP") == "true":
        logger.debug("Adding OM_DEBUG_HTTP=true to operator_installation_config")
        config["customEnvVars"] += "\&OM_DEBUG_HTTP=true"

    if local_operator():
        config["operator.replicas"] = "0"
    return config


@fixture(scope="module")
def monitored_appdb_operator_installation_config(operator_installation_config: dict[str, str]) -> dict[str, str]:
    """Returns the ConfigMap containing configuration data for the Operator to be created
    and for the AppDB to be monitored.
    Created in the single_e2e.sh"""
    config = operator_installation_config
    with_custom_env_var(config, "OPS_MANAGER_MONITOR_APPDB", "true")
    return config


def get_multi_cluster_operator_installation_config(namespace: str) -> dict[str, str]:
    """Returns the ConfigMap containing configuration data for the Operator to be created.
    Created in the single_e2e.sh"""
    config = KubernetesTester.read_configmap(
        namespace,
        "operator-installation-config",
        api_client=get_central_cluster_client(),
    )
    with_custom_env_var(config, "OPS_MANAGER_MONITOR_APPDB", MONITOR_APPDB_E2E_DEFAULT)
    return config


@fixture(scope="module")
def multi_cluster_operator_installation_config(
    central_cluster_client: kubernetes.client.ApiClient, namespace: str
) -> dict[str, str]:
    return get_multi_cluster_operator_installation_config(namespace)


@fixture(scope="module")
def multi_cluster_monitored_appdb_operator_installation_config(
    central_cluster_client: kubernetes.client.ApiClient,
    namespace: str,
    multi_cluster_operator_installation_config: dict[str, str],
) -> dict[str, str]:
    return with_custom_env_var(multi_cluster_operator_installation_config, "OPS_MANAGER_MONITOR_APPDB", "true")


@fixture(scope="module")
def operator_clusterwide(
    namespace: str,
    operator_installation_config: dict[str, str],
) -> Operator:
    return get_operator_clusterwide(namespace, operator_installation_config)


def get_operator_clusterwide(
    namespace,
    operator_installation_config,
    operator_config_extra_spec: Optional[dict] = None,
):
    helm_args = operator_installation_config.copy()
    helm_args["operator.watchNamespace"] = "*"
    operator = Operator(namespace=namespace, helm_args=helm_args).install()
    operator.apply_operator_config_and_wait(extra_spec=operator_config_extra_spec)
    return operator


@fixture(scope="module")
def operator_vault_secret_backend(
    namespace: str,
    monitored_appdb_operator_installation_config: dict[str, str],
) -> Operator:
    helm_args = monitored_appdb_operator_installation_config.copy()
    helm_args["operator.vaultSecretBackend.enabled"] = "true"
    operator = Operator(namespace=namespace, helm_args=helm_args).install()
    operator.apply_operator_config_and_wait()
    return operator


@fixture(scope="module")
def operator_vault_secret_backend_tls(
    namespace: str,
    monitored_appdb_operator_installation_config: dict[str, str],
) -> Operator:
    helm_args = monitored_appdb_operator_installation_config.copy()
    helm_args["operator.vaultSecretBackend.enabled"] = "true"
    helm_args["operator.vaultSecretBackend.tlsSecretRef"] = "vault-tls"
    operator = Operator(namespace=namespace, helm_args=helm_args).install()
    operator.apply_operator_config_and_wait()
    return operator


@fixture(scope="module")
def operator_config_extra_spec() -> dict:
    """Extra OperatorConfig spec merged into the CR when the operator config is applied during operator
    installation. Defaults to no extra configuration.

    Tests override this fixture to set OperatorConfig fields explicitly on the CR. For example, the
    automatic-recovery tests (CLOUDP-189433 / CLOUDP-229222) shorten the recovery back-off via
    {"automaticRecovery": {"delay": <seconds>}} so recovery triggers within the test window.
    """
    return {}


@fixture(scope="module")
def evergreen_task_id() -> str:
    return get_evergreen_task_id()


def get_evergreen_task_id():
    taskId = os.environ.get("TASK_ID", "")
    return taskId


@fixture(scope="module")
def managed_security_context() -> str:
    return os.environ.get("MANAGED_SECURITY_CONTEXT", "False")


@fixture(scope="module")
def aws_s3_client(evergreen_task_id: str) -> AwsS3Client:
    return get_aws_s3_client(evergreen_task_id)


def get_aws_s3_client(evergreen_task_id: str = ""):
    # mongodb-owner and mongodb-env are required tags for AWS resources.
    # environment and evg_task are used by scripts/evergreen/prepare_aws.sh to clean up buckets.
    tags = {
        "environment": "mongodb-enterprise-operator-tests",
        "mongodb-owner": "kubernetes-hosted-team@mongodb.com",
        "mongodb-env": "test",
    }

    if evergreen_task_id != "":
        tags["evg_task"] = evergreen_task_id

    return AwsS3Client("us-east-1", **tags)


@fixture(scope="module")
def cert_manager() -> str:
    result = install_cert_manager(
        cluster_client=get_central_cluster_client(),
        cluster_name=get_central_cluster_name(),
    )
    wait_for_cert_manager_ready(cluster_client=get_central_cluster_client())
    return result


@fixture(scope="module")
def issuer(cert_manager: str, namespace: str) -> str:
    return create_issuer(namespace=namespace, api_client=get_central_cluster_client())


@fixture(scope="module")
def intermediate_issuer(cert_manager: str, issuer: str, namespace: str) -> str:
    """
    This fixture creates an intermediate "Issuer" in the testing namespace
    """
    # Create the Certificate for the intermediate CA based on the issuer fixture
    from kubetester.certs import Certificate, Issuer

    intermediate_ca_cert = Certificate(namespace=namespace, name="intermediate-ca-issuer")
    intermediate_ca_cert["spec"] = {
        "isCA": True,
        "commonName": "intermediate-ca-issuer",
        "secretName": "intermediate-ca-secret",
        "issuerRef": {"name": issuer},
        "dnsNames": ["intermediate-ca.example.com"],
    }
    intermediate_ca_cert.create().block_until_ready()

    # Create the intermediate issuer
    issuer = Issuer(name="intermediate-ca-issuer", namespace=namespace)
    issuer["spec"] = {"ca": {"secretName": "intermediate-ca-secret"}}
    issuer.create().block_until_ready()

    return "intermediate-ca-issuer"


@fixture(scope="module")
def multi_cluster_issuer(
    cert_manager: str,
    namespace: str,
    central_cluster_client: kubernetes.client.ApiClient,
) -> str:
    return create_issuer(namespace, central_cluster_client)


@fixture(scope="module")
def multi_cluster_clusterissuer(
    cert_manager: str,
    namespace: str,
    central_cluster_client: kubernetes.client.ApiClient,
) -> str:
    return create_issuer(namespace, central_cluster_client, clusterwide=True)


@fixture(scope="module")
def issuer_ca_filepath():
    return get_issuer_ca_filepath()


def get_issuer_ca_filepath():
    return _fixture("ca-tls-full-chain.crt")


@fixture(scope="module")
def custom_logback_file_path():
    return _fixture("custom_logback.xml")


@fixture(scope="module")
def amazon_ca_1_filepath():
    return _fixture("amazon-ca-1.pem")


@fixture(scope="module")
def amazon_ca_2_filepath():
    return _fixture("amazon-ca-2.pem")


@fixture(scope="module")
def multi_cluster_issuer_ca_configmap(
    issuer_ca_filepath: str,
    namespace: str,
    central_cluster_client: kubernetes.client.ApiClient,
) -> str:
    return create_issuer_ca_configmap(issuer_ca_filepath, namespace, api_client=central_cluster_client)


def create_issuer_ca_configmap(
    issuer_ca_filepath: str,
    namespace: str,
    name: str = "issuer-ca",
    api_client: kubernetes.client.ApiClient | None = None,
):
    """This is the CA file which verifies the certificates signed by it."""
    ca = open(issuer_ca_filepath).read()
    # The operator expects the CA that validates Ops Manager is contained in
    # an entry with a name of "mms-ca.crt"
    data = {"ca-pem": ca, "mms-ca.crt": ca}
    create_or_update_configmap(namespace, name, data, api_client=api_client)
    return name


@fixture(scope="module")
def issuer_ca_configmap(issuer_ca_filepath: str, namespace: str) -> str:
    """This is the CA file which verifies the certificates signed by it."""
    ca = open(issuer_ca_filepath).read()

    # The operator expects the CA that validates Ops Manager is contained in
    # an entry with a name of "mms-ca.crt"
    data = {"ca-pem": ca, "mms-ca.crt": ca}

    name = "issuer-ca"
    create_or_update_configmap(namespace, name, data)
    return name


@fixture(scope="module")
def ops_manager_issuer_ca_configmap(issuer_ca_filepath: str, namespace: str) -> str:
    """
    This is the CA file which verifies the certificates signed by it.
    This CA is used to community with Ops Manager. This is needed by the database pods
    which talk to OM.
    """
    ca = open(issuer_ca_filepath).read()

    # The operator expects the CA that validates Ops Manager is contained in
    # an entry with a name of "mms-ca.crt"
    data = {"mms-ca.crt": ca}

    name = "ops-manager-issuer-ca"
    create_or_update_configmap(namespace, name, data)
    return name


@fixture(scope="module")
def app_db_issuer_ca_configmap(issuer_ca_filepath: str, namespace: str) -> str:
    """
    This is the custom ca used with the AppDB hosts. This can be the same as the one used
    for OM but does not need to be the same.
    """
    ca = open(issuer_ca_filepath).read()

    name = "app-db-issuer-ca"
    create_or_update_configmap(namespace, name, {"ca-pem": ca})
    return name


@fixture(scope="module")
def issuer_ca_plus(issuer_ca_filepath: str, namespace: str) -> Iterator[str]:
    """Returns the name of a ConfigMap which includes a custom CA and the full
    certificate chain for downloads.mongodb.com, fastdl.mongodb.org,
    downloads.mongodb.org. This allows for the use of a custom CA while still
    allowing the agent to download from MongoDB servers.

    """
    ca = open(issuer_ca_filepath).read()
    plus_ca = open(_fixture("downloads.mongodb.com.chained+root.crt")).read()

    # The operator expects the CA that validates Ops Manager is contained in
    # an entry with a name of "mms-ca.crt"
    data = {"ca-pem": ca + plus_ca, "mms-ca.crt": ca + plus_ca}

    name = "issuer-plus-ca"
    create_or_update_configmap(namespace, name, data, api_client=get_central_cluster_client())
    yield name


@fixture(scope="module")
def ca_path() -> str:
    """Returns a relative path to a file containing the CA.
    This is required to test TLS enabled connections to MongoDB like:

    def test_connect(replica_set: MongoDB, ca_path: str)
        replica_set.assert_connectivity(ca_path=ca_path)
    """
    return _fixture("ca-tls.crt")


@fixture(scope="module")
def custom_mdb_version() -> str:
    """Returns a CUSTOM_MDB_VERSION for Mongodb to be created/upgraded to for testing.
    Defaults to 5.0.14 (simplifies testing locally)"""
    return get_custom_mdb_version()


@fixture(scope="module")
def cluster_domain() -> str:
    return get_cluster_domain()


def get_custom_mdb_version():
    return os.getenv("CUSTOM_MDB_VERSION", "6.0.7")


def get_cluster_domain():
    return os.getenv("CLUSTER_DOMAIN", "cluster.local")


@fixture(scope="module")
def custom_mdb_prev_version() -> str:
    """Returns a CUSTOM_MDB_PREV_VERSION for Mongodb to be created/upgraded to for testing.
    Defaults to 5.0.1 (simplifies testing locally)"""
    return os.getenv("CUSTOM_MDB_PREV_VERSION", "5.0.1")


@fixture(scope="module")
def custom_appdb_version(custom_mdb_version: str) -> str:
    """Returns a CUSTOM_APPDB_VERSION for AppDB to be created/upgraded to for testing,
    defaults to custom_mdb_version() (in most cases we need to use the same version for MongoDB as for AppDB)
    """

    return get_custom_appdb_version(custom_mdb_version)


def get_custom_appdb_version(custom_mdb_version: str = get_custom_mdb_version()):
    return os.getenv("CUSTOM_APPDB_VERSION", f"{custom_mdb_version}-ent")


@fixture(scope="module")
def custom_version() -> str:
    """Returns a CUSTOM_OM_VERSION for OM.
    Defaults to 5.0+ (for development)"""
    # The variable is set in context files with one of the values ops_manager_60_latest or ops_manager_70_latest
    # in .evergreen.yml
    return get_custom_om_version()


def get_custom_om_version():
    return os.getenv("CUSTOM_OM_VERSION", "8.0.26")


@fixture(scope="module")
def default_operator(
    namespace: str,
    operator_installation_config: dict[str, str],
    central_cluster_name: str,
    multi_cluster_operator_installation_config: dict[str, str],
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
    operator_config_extra_spec: dict,
) -> Operator:
    if is_multi_cluster():
        return get_multi_cluster_operator(
            namespace,
            central_cluster_name,
            multi_cluster_operator_installation_config,
            central_cluster_client,
            member_cluster_clients,
            member_cluster_names,
            operator_config_extra_spec=operator_config_extra_spec,
        )
    return get_default_operator(
        namespace, operator_installation_config, operator_config_extra_spec=operator_config_extra_spec
    )


def get_default_operator(
    namespace: str,
    operator_installation_config: dict[str, str],
    apply_crds_first: bool = False,
    operator_config_extra_spec: Optional[dict] = None,
) -> Operator:
    """Installs/upgrades a default Operator used by any test not interested in some custom Operator setting.
    TODO we use the helm template | kubectl apply -f process so far as Helm install/upgrade needs more refactoring in
    the shared environment"""
    operator = Operator(
        namespace=namespace,
        helm_args=operator_installation_config,
    ).upgrade(apply_crds_first=apply_crds_first)

    operator.apply_operator_config_and_wait(extra_spec=operator_config_extra_spec)

    return operator


@fixture(scope="module")
def operator_with_monitored_appdb(
    namespace: str,
    monitored_appdb_operator_installation_config: dict[str, str],
) -> Operator:
    """Installs/upgrades a default Operator used by any test that needs the AppDB monitoring enabled."""
    operator = Operator(
        namespace=namespace,
        helm_args=monitored_appdb_operator_installation_config,
    ).upgrade()
    operator.apply_operator_config_and_wait()
    return operator


def get_central_cluster_name():
    central_cluster = LEGACY_CENTRAL_CLUSTER_NAME
    if is_multi_cluster():
        central_cluster = os.environ.get("CENTRAL_CLUSTER")
        if not central_cluster:
            raise ValueError("No central cluster specified in environment variable CENTRAL_CLUSTER!")
    return central_cluster


def is_multi_cluster():
    return len(os.getenv("MEMBER_CLUSTERS", "")) > 0


@fixture(scope="module")
def central_cluster_name() -> str:
    return get_central_cluster_name()


def get_central_cluster_client() -> kubernetes.client.ApiClient:
    if is_multi_cluster():
        return get_cluster_clients()[get_central_cluster_name()]
    else:
        return kubernetes.client.ApiClient()


@fixture(scope="module")
def central_cluster_client() -> kubernetes.client.ApiClient:
    return get_central_cluster_client()


def get_member_cluster_names() -> List[str]:
    if is_multi_cluster():
        member_clusters = os.environ.get("MEMBER_CLUSTERS")
        if not member_clusters:
            raise ValueError("No member clusters specified in environment variable MEMBER_CLUSTERS!")
        return sorted(member_clusters.split())
    else:
        return []


@fixture(scope="module")
def member_cluster_names() -> List[str]:
    return get_member_cluster_names()


def get_member_cluster_clients(cluster_mapping: Optional[dict[str, int]] = None) -> List[MultiClusterClient]:
    if not is_multi_cluster():
        return [MultiClusterClient(kubernetes.client.ApiClient(), LEGACY_CENTRAL_CLUSTER_NAME)]

    member_cluster_clients = []
    for i, cluster_name in enumerate(sorted(get_member_cluster_names())):
        cluster_idx = i

        if cluster_mapping:
            cluster_idx = cluster_mapping[cluster_name]

        member_cluster_clients.append(
            MultiClusterClient(get_cluster_clients()[cluster_name], cluster_name, cluster_idx)
        )

    return member_cluster_clients


def get_member_cluster_client_map(deployment_state: Optional[dict[str, Any]] = None) -> dict[str, MultiClusterClient]:
    return {
        multi_cluster_client.cluster_name: multi_cluster_client
        for multi_cluster_client in get_member_cluster_clients(deployment_state)
    }


def get_member_cluster_api_client(
    member_cluster_name: Optional[str],
) -> kubernetes.client.ApiClient:
    if is_member_cluster(member_cluster_name):
        assert member_cluster_name is not None
        return get_cluster_clients()[member_cluster_name]
    else:
        return kubernetes.client.ApiClient()


@fixture(scope="module")
def disable_istio(
    namespace: str,
    member_cluster_clients: List[MultiClusterClient],
):
    for mcc in member_cluster_clients:
        api = client.CoreV1Api(api_client=mcc.api_client)
        labels = {"istio-injection": "disabled"}
        ns = api.read_namespace(name=namespace)
        ns.metadata.labels.update(labels)
        api.replace_namespace(name=namespace, body=ns)
    return None


@fixture(scope="module")
def member_cluster_clients() -> List[MultiClusterClient]:
    return get_member_cluster_clients()


@fixture(scope="module")
def multi_cluster_operator(
    namespace: str,
    central_cluster_name: str,
    multi_cluster_operator_installation_config: dict[str, str],
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
    operator_config_extra_spec: dict,
) -> Operator:
    return get_multi_cluster_operator(
        namespace,
        central_cluster_name,
        multi_cluster_operator_installation_config,
        central_cluster_client,
        member_cluster_clients,
        member_cluster_names,
        operator_config_extra_spec=operator_config_extra_spec,
    )


def get_multi_cluster_operator(
    namespace: str,
    central_cluster_name: str,
    multi_cluster_operator_installation_config: dict[str, str],
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
    apply_crds_first: bool = False,
    operator_config_extra_spec: Optional[dict] = None,
    create_managed_certificate_roles: bool = False,
) -> Operator:
    os.environ["HELM_KUBECONTEXT"] = central_cluster_name

    helm_opts = {
        "operator.name": MULTI_CLUSTER_OPERATOR_NAME,
    }
    # The chart creates the operator RBAC, so the cert-manager RBAC that operator-managed
    # certificates need is granted through the chart value.
    if create_managed_certificate_roles:
        helm_opts["security.managedCertificate.enabled"] = "true"
    return _install_multi_cluster_operator(
        namespace,
        multi_cluster_operator_installation_config,
        central_cluster_client,
        member_cluster_clients,
        helm_opts,
        central_cluster_name,
        apply_crds_first=apply_crds_first,
        operator_config_extra_spec=operator_config_extra_spec,
        configure_member_clusters=member_cluster_names,
    )


@fixture(scope="module")
def multi_cluster_operator_with_monitored_appdb(
    namespace: str,
    central_cluster_name: str,
    multi_cluster_monitored_appdb_operator_installation_config: dict[str, str],
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
) -> Operator:
    print(f"\nSetting HELM_KUBECONTEXT to {central_cluster_name}")
    os.environ["HELM_KUBECONTEXT"] = central_cluster_name

    return _install_multi_cluster_operator(
        namespace,
        multi_cluster_monitored_appdb_operator_installation_config,
        central_cluster_client,
        member_cluster_clients,
        {
            "operator.name": MULTI_CLUSTER_OPERATOR_NAME,
        },
        central_cluster_name,
        configure_member_clusters=member_cluster_names,
    )


@fixture(scope="module")
def multi_cluster_operator_manual_remediation(
    namespace: str,
    central_cluster_name: str,
    multi_cluster_operator_installation_config: dict[str, str],
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
) -> Operator:
    os.environ["HELM_KUBECONTEXT"] = central_cluster_name
    return _install_multi_cluster_operator(
        namespace,
        multi_cluster_operator_installation_config,
        central_cluster_client,
        member_cluster_clients,
        {
            "operator.name": MULTI_CLUSTER_OPERATOR_NAME,
            "multiCluster.performFailOver": "false",
        },
        central_cluster_name,
        configure_member_clusters=member_cluster_names,
    )


@fixture(scope="module")
def multi_cluster_operator_no_cluster_mongodb_roles(
    namespace: str,
    central_cluster_name: str,
    multi_cluster_operator_installation_config: dict[str, str],
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
    apply_crds_first: bool = False,
) -> Operator:
    os.environ["HELM_KUBECONTEXT"] = central_cluster_name

    # The opt-in ClusterMongoDBRole RBAC is applied out-of-band with kubectl (not Helm), so a Helm
    # reinstall leaves it behind; delete it explicitly so the operator starts with the feature off.
    rbac_names = member_cluster_rbac_names(namespace)
    delete_cluster_role_binding(rbac_names.clustermongodbrole_cluster_role, api_client=central_cluster_client)
    delete_cluster_role(rbac_names.clustermongodbrole_cluster_role, api_client=central_cluster_client)

    return _install_multi_cluster_operator(
        namespace,
        multi_cluster_operator_installation_config,
        central_cluster_client,
        member_cluster_clients,
        {
            "operator.name": MULTI_CLUSTER_OPERATOR_NAME,
        },
        central_cluster_name,
        apply_crds_first=apply_crds_first,
        configure_member_clusters=member_cluster_names,
    )


def get_multi_cluster_operator_clustermode(
    namespace: str, member_clusters_workload_namespaces: Optional[str] = None
) -> Operator:
    os.environ["HELM_KUBECONTEXT"] = get_central_cluster_name()
    return _install_multi_cluster_operator(
        namespace,
        get_multi_cluster_operator_installation_config(namespace),
        get_central_cluster_client(),
        get_member_cluster_clients(),
        {
            "operator.name": MULTI_CLUSTER_OPERATOR_NAME,
            "operator.watchNamespace": "*",
        },
        get_central_cluster_name(),
        configure_member_clusters=get_member_cluster_names(),
        # The operator watches all namespaces, so member RBAC must be rendered cluster-scoped
        # (ClusterRoles instead of per-namespace Roles) via --operator-cluster-scoped. Member-cluster
        # caches are scoped from the operator's watchNamespace, so the member RBAC scope must cover it.
        member_clusters_workload_namespaces=member_clusters_workload_namespaces,
        member_clusters_operator_cluster_scoped=True,
    )


@fixture(scope="module")
def multi_cluster_operator_clustermode(
    namespace: str,
    central_cluster_name: str,
    multi_cluster_operator_installation_config: dict[str, str],
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
    cluster_clients: Dict[str, kubernetes.client.ApiClient],
) -> Operator:
    return get_multi_cluster_operator_clustermode(namespace)


@fixture(scope="module")
def install_multi_cluster_operator_set_members_fn(
    namespace: str,
    central_cluster_name: str,
    multi_cluster_operator_installation_config: dict[str, str],
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
) -> Callable[[List[str]], Operator]:
    def _fn(member_cluster_names: List[str]) -> Operator:
        os.environ["HELM_KUBECONTEXT"] = central_cluster_name
        return _install_multi_cluster_operator(
            namespace,
            multi_cluster_operator_installation_config,
            central_cluster_client,
            member_cluster_clients,
            {
                "operator.name": MULTI_CLUSTER_OPERATOR_NAME,
            },
            central_cluster_name,
            configure_member_clusters=member_cluster_names,
        )

    return _fn


def _install_multi_cluster_operator(
    namespace: str,
    multi_cluster_operator_installation_config: dict[str, str],
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    helm_opts: dict[str, str],
    central_cluster_name: str,
    operator_name: Optional[str] = MULTI_CLUSTER_OPERATOR_NAME,
    helm_chart_path: Optional[str] = None,
    custom_operator_version: Optional[str] = None,
    apply_crds_first: bool = False,
    create_operator_config: bool = True,
    operator_config_extra_spec: Optional[dict] = None,
    configure_member_clusters: Optional[List[str]] = None,
    member_clusters_workload_namespaces: Optional[str] = None,
    member_clusters_operator_cluster_scoped: bool = False,
    member_clusters_operator_cluster_mongodb_role: bool = False,
) -> Operator:
    multi_cluster_operator_installation_config.update(helm_opts)

    # The Operator will be installed from the following repo, so adding it first
    helm_repo_add("mongodb", "https://mongodb.github.io/helm-charts")

    helm_chart_path, operator_version = helm_chart_path_and_version(
        helm_chart_path or "", custom_operator_version or ""
    )

    # Only the released baseline needs this: it renders the chart's database-roles onto the member
    # clusters, which generate-resources already does for the new path.
    if configure_member_clusters is None:
        prepare_multi_cluster_namespaces(
            namespace,
            multi_cluster_operator_installation_config,
            member_cluster_clients,
            central_cluster_name,
            skip_central_cluster=True,
            helm_chart_path=helm_chart_path,
            helm_chart_version=operator_version,
        )

    operator = Operator(
        name=operator_name,
        namespace=namespace,
        helm_args=multi_cluster_operator_installation_config,
        api_client=central_cluster_client,
        helm_chart_path=helm_chart_path,
        operator_version=custom_operator_version,
    ).upgrade(multi_cluster=True, custom_operator_version=custom_operator_version, apply_crds_first=apply_crds_first)

    # Legacy operators (e.g. MEKO, used as the starting point of upgrade tests) do not ship the
    # OperatorConfig CRD, so creating the CR would fail. Such installs pass create_operator_config=False
    # and the upgrade test creates the CR explicitly once the CRD has been applied.
    if create_operator_config:
        operator.apply_operator_config_and_wait(multi_cluster=True, extra_spec=operator_config_extra_spec)
    else:
        operator.wait_for_operator_ready()

    # Apply member-cluster RBAC and register each MemberCluster CR + credential Secret. Works the
    # same for the in-cluster and local operator, since pytest runs in the same network vantage as
    # the operator either way. If the central cluster also serves as a member, it's included in
    # configure_member_clusters and gets the same treatment as any other member; the identity
    # ConfigMap created on the central cluster restarts the operator when it first appears, so
    # wait for the restart and the webhook before returning.
    if configure_member_clusters is not None:
        assert operator_name is not None
        restart_count = None
        if central_cluster_name in configure_member_clusters and not local_operator():
            # The operator restarts when the identity ConfigMap first appears, so expect a
            # restart only when it is absent: upgrade flows configure members before installing
            # the operator, which then boots with the ConfigMap already present.
            try:
                read_configmap(namespace, "mck-member-cluster", api_client=central_cluster_client)
            except client.rest.ApiException as e:
                if e.status != 404:
                    raise
                restart_count = wait_for_operator_pod_present(
                    namespace, operator_name, api_client=central_cluster_client
                )
        configure_multi_cluster_members(
            configure_member_clusters,
            namespace,
            namespace,
            central_cluster_name,
            workload_namespaces=member_clusters_workload_namespaces,
            operator_cluster_scoped=member_clusters_operator_cluster_scoped,
            operator_cluster_mongodb_role=member_clusters_operator_cluster_mongodb_role,
            workload_image_pull_secrets=multi_cluster_operator_installation_config.get("registry.imagePullSecrets"),
        )
        if restart_count is not None:
            wait_for_operator_pod_restart(namespace, operator_name, restart_count, api_client=central_cluster_client)
        operator.wait_for_operator_ready()
        if restart_count is not None:
            operator.wait_for_operator_webhook_ready(multi_cluster=True)

    # If we're running locally, then immediately after installing the deployment, we scale it to zero.
    # This way operator in POD is not interfering with locally running one.
    if local_operator():
        client.AppsV1Api(api_client=central_cluster_client).patch_namespaced_deployment_scale(
            namespace=namespace,
            name=operator.name,
            body={"spec": {"replicas": 0}},
        )

    return operator


@fixture(scope="module")
def official_operator(
    namespace: str,
    managed_security_context: str,
    operator_installation_config: dict[str, str],
    central_cluster_name: str,
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
) -> Operator:
    return install_official_operator(
        namespace,
        managed_security_context,
        operator_installation_config,
        central_cluster_name,
        central_cluster_client,
        member_cluster_clients,
        member_cluster_names,
        helm_chart_path=MCK_HELM_CHART,
        operator_name=OPERATOR_NAME,
        operator_image=OFFICIAL_OPERATOR_IMAGE_NAME,
    )


@fixture(scope="module")
def official_meko_operator(
    namespace: str,
    managed_security_context: str,
    operator_installation_config: Dict[str, str],
    central_cluster_name: str,
    central_cluster_client: client.ApiClient,
    member_cluster_clients: List[MultiClusterClient],
    member_cluster_names: List[str],
) -> Operator:
    return install_official_operator(
        namespace,
        managed_security_context,
        operator_installation_config,
        central_cluster_name,
        central_cluster_client,
        member_cluster_clients,
        member_cluster_names,
        helm_chart_path=LEGACY_OPERATOR_CHART,
        operator_name=LEGACY_OPERATOR_NAME,
        operator_image=LEGACY_OPERATOR_IMAGE_NAME,
        # The legacy operator does not ship the OperatorConfig CRD, so the CR cannot be created here.
        create_operator_config=False,
    )


# In 1.27.0, we changed the way we manage the deployment state. We use this fixture to test the upgrade path from this
# version, to ensure we do not break the state
def install_legacy_deployment_state_meko(
    namespace: str,
    managed_security_context: str,
    operator_installation_config: dict[str, str],
    central_cluster_name=None,  # These 4 fields apply to multi cluster operator only
    central_cluster_client=None,
    member_cluster_clients=None,
    member_cluster_names=None,
):
    logger.info(
        f"Installing the operator from chart {LEGACY_OPERATOR_CHART}, with version {LEGACY_DEPLOYMENT_STATE_VERSION}"
    )
    operator = install_official_operator(
        namespace,
        managed_security_context,
        operator_installation_config,
        central_cluster_name=central_cluster_name,  # These 4 fields apply to multi cluster operator only
        central_cluster_client=central_cluster_client,
        member_cluster_clients=member_cluster_clients,
        member_cluster_names=member_cluster_names,
        custom_operator_version=LEGACY_DEPLOYMENT_STATE_VERSION,
        helm_chart_path=LEGACY_OPERATOR_CHART,  # We are testing the upgrade from legacy state management, introduced in MEKO
        operator_name=LEGACY_OPERATOR_NAME,
        operator_image=LEGACY_OPERATOR_IMAGE_NAME,
        # The legacy operator does not ship the OperatorConfig CRD, so the CR cannot be created here.
        create_operator_config=False,
    )
    operator.wait_for_operator_ready()
    # Dumping deployments in logs ensures we are using the correct operator version
    log_deployments_info(namespace)


def install_official_operator(
    namespace: str,
    managed_security_context: str,
    operator_installation_config: dict[str, str],
    central_cluster_name: Optional[str],
    central_cluster_client: Optional[client.ApiClient],
    member_cluster_clients: Optional[List[MultiClusterClient]],
    member_cluster_names: Optional[List[str]],
    custom_operator_version: Optional[str] = None,
    helm_chart_path: Optional[str] = MCK_HELM_CHART,
    operator_name: Optional[str] = OPERATOR_NAME,
    operator_image: Optional[str] = OFFICIAL_OPERATOR_IMAGE_NAME,
    create_operator_config: bool = True,
) -> Operator:
    """
    Installs the Operator from the official Helm Chart.

    The version installed is always the latest version published as a Helm Chart.
    """
    logger.debug(
        f"Installing latest released {'multi' if is_multi_cluster() else 'single'} cluster operator from helm charts"
    )
    from kubetester.kubetester import released_agent_config

    operator_installation_config = released_agent_config(operator_installation_config)

    # When running in Openshift "managedSecurityContext" will be true.
    # When running in kind "managedSecurityContext" will be false, but still use the ubi images.
    helm_args = {
        "registry.imagePullSecrets": operator_installation_config["registry.imagePullSecrets"],
        "managedSecurityContext": managed_security_context,
    }

    # For upgrade tests in patch builds, we need to use ECR registries for workload images
    # (OpsManager, Agent, etc.) since new versions may not be released to quay.io yet.
    # The operator itself still comes from the official helm chart, but resources it creates
    # should use the dev registries where unreleased images are available.
    # For staging/release builds, images are already published to quay.io, so we use quay.io
    # to verify the actual public release path.
    build_scenario = operator_installation_config.get("buildScenario", "")
    if build_scenario == "patch":
        logger.debug("Patch build detected: using ECR registries for workload images in upgrade tests")
        # Override OM registry for ALL operators (including legacy) - OM version tags are standard (e.g., 7.0.21)
        if "registry.opsManager" in operator_installation_config:
            helm_args["registry.opsManager"] = operator_installation_config["registry.opsManager"]

        # Only override Agent registry for current operator (not legacy) because legacy operators
        # use different agent tag formats (e.g., 13.21.0.9059-1_1.27.0) that don't exist in ECR.
        # Init images are already released to quay.io and don't need ECR override.
        if custom_operator_version is None and "registry.agent" in operator_installation_config:
            helm_args["registry.agent"] = operator_installation_config["registry.agent"]

    # Note, that we don't intend to install the official Operator to standalone clusters (kops/openshift) as we want to
    # avoid damaged CRDs. But we may need to install the "openshift like" environment to Kind instead of the "ubi"
    # images are used for installing the dev Operator
    assert operator_image is not None
    helm_args["operator.operator_image_name"] = operator_image

    # Note:
    # We might want in the future to install CRDs when performing upgrade/downgrade tests, the helm install only takes
    # care of the operator deployment.
    # A solution is to clone and checkout our helm_charts repository, and apply the CRDs from the right branch
    # Leaving below a code snippet to check out the right branch
    """
    # Version stored in env variable has format "1.27.0", tag name has format "enterprise-operator-1.27.0"
    if custom_operator_version:
        checkout_branch = f"enterprise-operator-{custom_operator_version}"
    else:
        checkout_branch = "main"

    temp_dir = tempfile.mkdtemp()
    # Values files are now located in `helm-charts` repo.
    clone_and_checkout(
        "https://github.com/mongodb/helm-charts",
        temp_dir,
        checkout_branch,  # branch or tag to check out from helm-charts.
    )
    """

    if is_multi_cluster():
        assert member_cluster_names is not None
        assert operator_name is not None
        assert central_cluster_name is not None
        os.environ["HELM_KUBECONTEXT"] = central_cluster_name
        # Every baseline we install today is pre-2.x, so the legacy flow is hardcoded. A baseline on a
        # released 2.x chart would instead need generate-resources/-registration from a released
        # 2.x plugin, so dispatch on the baseline's major once that exists.
        # Skipped for a local operator: installing a released in-cluster baseline is a CI-only flow.
        if not local_operator():
            run_legacy_kube_config_creation_tool(
                member_cluster_names,
                namespace,
                namespace,
                member_cluster_names,
                service_account_name=operator_name + "-multi-cluster",
                operator_name=operator_name,
            )
        operator_name = operator_name + "-multi-cluster"
        # The released (pre-2.x) charts still need the legacy multiCluster.clusters value. It is
        # no longer in the shared operator-installation-config ConfigMap, so derive it locally from
        # MEMBER_CLUSTERS using helm --set list syntax ({a,b,c}), which kubetester's
        # _create_helm_args passes through unescaped.
        helm_args.update(
            {
                "operator.name": operator_name,
                # override the serviceAccountName for the operator deployment
                "operator.createOperatorServiceAccount": "false",
                "multiCluster.clusters": "{" + ",".join(member_cluster_names) + "}",
            }
        )
        # The "official" Operator will be installed from the Helm Repo ("mongodb/enterprise-operator")
        # but workload images (OpsManager, Agent, etc.) will use dev registries from operator_installation_config
        # to support testing unreleased versions in patch builds.
        assert member_cluster_clients is not None
        assert central_cluster_client is not None
        return _install_multi_cluster_operator(
            namespace,
            helm_args,
            central_cluster_client,
            member_cluster_clients,
            helm_opts=helm_args,
            central_cluster_name=get_central_cluster_name(),
            helm_chart_path=helm_chart_path,
            custom_operator_version=custom_operator_version,
            operator_name=operator_name,
            create_operator_config=create_operator_config,
        )
    else:
        # When testing the UBI image type we need to assume a few things
        # The "official" Operator will be installed, from the Helm Repo ("mongodb/enterprise-operator")
        return Operator(
            namespace=namespace,
            helm_args=helm_args,
            helm_chart_path=helm_chart_path,
            name=operator_name,
        ).install(custom_operator_version=custom_operator_version)


# Function dumping the list of deployments and all their container images in logs.
# This is useful for example to ensure we are installing the correct operator version.
def log_deployments_info(namespace: str):
    logger.debug(f"Dumping deployments list and container images in namespace {namespace}:")
    logger.debug(log_deployment_and_images(get_deployments(namespace)))


def log_deployment_and_images(deployments):
    images, deployment_names = extract_container_images_and_deployments(deployments)
    for deployment in deployment_names:
        logger.debug(f"Deployment {deployment} contains images {images.get(deployment, 'error_getting_key')}")


# Extract container images and deployments names from the nested dict returned by kubetester
# Handles any missing key gracefully
def extract_container_images_and_deployments(deployments) -> tuple[dict[str, list[str]], list[str]]:
    deployment_images: dict[str, list[str]] = {}
    deployment_names: list[str] = []
    deployments = deployments.to_dict()

    if "items" not in deployments:
        logger.debug("Error: 'items' field not found in the response.")
        return deployment_images, deployment_names

    for deployment in deployments.get("items", []):
        try:
            deployment_name = deployment["metadata"].get("name", "Unknown")
            deployment_names.append(deployment_name)
            containers = deployment["spec"]["template"]["spec"].get("containers", [])

            # Extract images used by each container in the deployment
            images = [container.get("image", "No Image Specified") for container in containers]

            # Store it in a dictionary, to be logged outside of this function
            deployment_images[deployment_name] = images

        except KeyError as e:
            logger.debug(
                f"KeyError: Missing expected key in deployment {deployment.get('metadata', {}).get('name', 'Unknown')} - {e}"
            )
        except Exception as e:
            logger.debug(
                f"Error: An unexpected error occurred for deployment {deployment.get('metadata', {}).get('name', 'Unknown')} - {e}"
            )

    return deployment_images, deployment_names


def setup_agent_config(agent, with_process_support):
    log_rotate_config_for_process = {
        "sizeThresholdMB": "100",
        "percentOfDiskspace": "0.4",
        "numTotal": 10,
        "timeThresholdHrs": 1,
        "numUncompressed": 2,
    }

    log_rotate_for_backup_monitoring = {"sizeThresholdMB": 100, "timeThresholdHrs": 10}

    agent["backupAgent"] = {}
    agent["monitoringAgent"] = {}

    if with_process_support:
        agent["mongod"] = {}
        agent["mongod"]["logRotate"] = log_rotate_config_for_process
        agent["mongod"]["auditlogRotate"] = log_rotate_config_for_process

    agent["backupAgent"]["logRotate"] = log_rotate_for_backup_monitoring
    agent["monitoringAgent"]["logRotate"] = log_rotate_for_backup_monitoring


def setup_log_rotate_for_agents(resource, with_process_support=True):
    if "agent" not in resource["spec"] or resource["spec"]["agent"] is None:
        resource["spec"]["agent"] = {}
    setup_agent_config(resource["spec"]["agent"], with_process_support)


def assert_log_rotation_process(process, with_process_support=True):
    if with_process_support:
        _assert_log_rotation_process(process, "logRotate")
        _assert_log_rotation_process(process, "auditLogRotate")


def _assert_log_rotation_process(process, key):
    assert process[key]["sizeThresholdMB"] == 100
    assert process[key]["timeThresholdHrs"] == 1
    assert process[key]["percentOfDiskspace"] == 0.4
    assert process[key]["numTotal"] == 10
    assert process[key]["numUncompressed"] == 2


def assert_log_rotation_backup_monitoring(agent_config):
    assert agent_config["logRotate"]["sizeThresholdMB"] == 100
    assert agent_config["logRotate"]["timeThresholdHrs"] == 10


def _read_multi_cluster_config_value(value: str) -> str:
    multi_cluster_config_dir = os.environ.get("MULTI_CLUSTER_CONFIG_DIR", MULTI_CLUSTER_CONFIG_DIR)
    filepath = f"{multi_cluster_config_dir}/{value}".rstrip()
    if not os.path.isfile(filepath):
        raise ValueError(f"{filepath} does not exist!")
    with open(filepath, "r") as f:
        return f.read().strip()


def _get_client_for_cluster(
    cluster_name: str,
) -> kubernetes.client.api_client.ApiClient:
    token = _read_multi_cluster_config_value(cluster_name)

    if not token:
        raise ValueError(f"No token found for cluster {cluster_name}")

    configuration = kubernetes.client.Configuration()
    kube_config_file = os.environ.get("KUBECONFIG", KUBECONFIG_FILEPATH)
    kubernetes.config.load_kube_config(
        context=cluster_name,
        config_file=kube_config_file,
        client_configuration=configuration,
    )
    configuration.proxy = kube_config_proxy_url(kube_config_file, cluster_name)
    configuration.host = CLUSTER_HOST_MAPPING.get(cluster_name, configuration.host)

    configuration.verify_ssl = False
    configuration.api_key = {"authorization": f"Bearer {token}"}
    configuration.retries = _K8S_RETRY
    return kubernetes.client.api_client.ApiClient(configuration=configuration)


def install_cert_manager(
    cluster_client: Optional[client.ApiClient] = None,
    cluster_name: Optional[str] = None,
    name="cert-manager",
    version="v1.5.4",
) -> str:
    if is_member_cluster(cluster_name):
        # ensure we cert-manager in the member clusters.
        assert cluster_name is not None
        os.environ["HELM_KUBECONTEXT"] = cluster_name

    install_required = True

    if running_locally():
        webhook_ready = is_pod_ready(
            name,
            f"app.kubernetes.io/instance={name},app.kubernetes.io/component=webhook",
            api_client=cluster_client,
        )
        controller_ready = is_pod_ready(
            name,
            f"app.kubernetes.io/instance={name},app.kubernetes.io/component=controller",
            api_client=cluster_client,
        )
        if webhook_ready is not None and controller_ready is not None:
            print("Cert manager already installed, skipping helm install")
            install_required = False

    if install_required:
        helm_install_from_chart(
            name,  # cert-manager is installed on a specific namespace
            name,
            f"jetstack/{name}",
            version=version,
            custom_repo=("jetstack", "https://charts.jetstack.io"),
            helm_args={"installCRDs": "true"},
        )

    return name


def wait_for_cert_manager_ready(
    cluster_client: Optional[client.ApiClient] = None,
    namespace="cert-manager",
):
    # waits until the cert-manager webhook and controller are Ready, otherwise creating
    # Certificate Custom Resources will fail.
    get_pod_when_ready(
        namespace,
        f"app.kubernetes.io/instance={namespace},app.kubernetes.io/component=webhook",
        api_client=cluster_client,
    )
    get_pod_when_ready(
        namespace,
        f"app.kubernetes.io/instance={namespace},app.kubernetes.io/component=controller",
        api_client=cluster_client,
    )


def get_cluster_clients() -> dict[str, kubernetes.client.api_client.ApiClient]:
    if not is_multi_cluster():
        return {
            LEGACY_CENTRAL_CLUSTER_NAME: kubernetes.client.ApiClient(),
        }

    member_clusters = [
        _read_multi_cluster_config_value("member_cluster_1"),
        _read_multi_cluster_config_value("member_cluster_2"),
    ]

    if len(get_member_cluster_names()) == 3:
        member_clusters.append(_read_multi_cluster_config_value("member_cluster_3"))
    return get_clients_for_clusters(member_clusters)


@fixture(scope="module")
def cluster_clients() -> dict[str, kubernetes.client.api_client.ApiClient]:
    return get_cluster_clients()


def get_clients_for_clusters(
    member_cluster_names: List[str],
) -> dict[str, kubernetes.client.ApiClient]:
    if not is_multi_cluster():
        return {
            LEGACY_CENTRAL_CLUSTER_NAME: kubernetes.client.ApiClient(),
        }

    central_cluster = _read_multi_cluster_config_value("central_cluster")

    return {c: _get_client_for_cluster(c) for c in ([central_cluster] + member_cluster_names)}


def get_api_servers_from_pod_kubeconfig(kubeconfig: str, cluster_clients: Dict[str, kubernetes.client.ApiClient]):
    api_servers = dict()
    fd, kubeconfig_tmp_path = tempfile.mkstemp()
    with os.fdopen(fd, "w") as fp:
        fp.write(kubeconfig)

        for cluster_name, cluster_client in cluster_clients.items():
            configuration = kubernetes.client.Configuration()
            kubernetes.config.load_kube_config(
                context=cluster_name,
                config_file=kubeconfig_tmp_path,
                client_configuration=configuration,
            )
            api_servers[cluster_name] = configuration.host

    return api_servers


def _mck1x_multi_cluster_plugin_path() -> str:
    """Path to a released MCK 1.x kubectl-mongodb plugin, installed into the test image."""
    return os.getenv(
        "MCK1X_MULTI_CLUSTER_KUBE_CONFIG_CREATOR_PATH",
        "multi-cluster-kube-config-creator-mck1x",
    )


def run_legacy_kube_config_creation_tool(
    member_clusters: List[str],
    central_namespace: str,
    member_namespace: str,
    member_cluster_names: list[str],
    cluster_scoped: bool = False,
    service_account_name: str = "mongodb-kubernetes-operator-multi-cluster",
    operator_name: str = OPERATOR_NAME,
):
    """Provision the pre-`MemberCluster` install flow: kubeconfig Secret + member-list ConfigMap.

    "Legacy" is the flow, not a product — it is the only discovery mechanism MEKO and MCK 1.x
    understand. Resource names come from the flags, so one released MCK 1.x plugin serves both.
    """
    central_cluster = _read_multi_cluster_config_value("central_cluster")
    member_clusters_str = ",".join(member_clusters)
    args: list[str] = [
        _mck1x_multi_cluster_plugin_path(),
        "multicluster",
        "setup",
        "--member-clusters",
        member_clusters_str,
        "--central-cluster",
        central_cluster,
        "--member-cluster-namespace",
        member_namespace,
        "--central-cluster-namespace",
        central_namespace,
        "--service-account",
        service_account_name,
        "--operator-name",
        operator_name,
    ]

    if os.getenv("MULTI_CLUSTER_CREATE_SERVICE_ACCOUNT_TOKEN_SECRETS") == "true":
        args.append("--create-service-account-secrets")

    if not local_operator():
        api_servers = get_api_servers_from_test_pod_kubeconfig(member_namespace, member_cluster_names)

        if len(api_servers) > 0:
            args.append("--member-clusters-api-servers")
            args.append(",".join([api_servers[member_cluster] for member_cluster in member_clusters]))

    if cluster_scoped:
        args.append("--cluster-scoped")

    try:
        print(f"Running legacy multi-cluster cli setup tool: {' '.join(args)}")
        subprocess.check_output(args, stderr=subprocess.STDOUT)
        print("Finished running legacy multi-cluster cli setup tool")
    except subprocess.CalledProcessError as exc:
        print(f"Status: FAIL Reason: {exc.output}")
        raise exc


def _multi_cluster_plugin_path() -> str:
    """Path to the built kubectl-mongodb plugin binary."""
    return os.getenv("KUBECTL_MONGODB_PATH", "kubectl-mongodb")


def _kubectl_apply_to_context(context: str, manifests: bytes):
    """`kubectl apply -f -` the given manifests against a named kubeconfig context. Member and
    central cluster names double as kubeconfig context names in the E2E harness, and the
    ambient KUBECONFIG already carries cluster-reachable API-server addresses."""
    print(f"Applying generated manifests to context {context}")
    subprocess.run(
        ["kubectl", "--context", context, "apply", "-f", "-"],
        input=manifests,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        check=True,
    )


def generate_and_apply_member_resources(
    member_clusters: List[str],
    member_namespace: str,
    workload_namespaces: Optional[str] = None,
    operator_cluster_scoped: bool = False,
    operator_cluster_mongodb_role: bool = False,
    workload_image_pull_secrets: Optional[str] = None,
):
    """Render and apply member-cluster RBAC to each member cluster."""
    plugin = _multi_cluster_plugin_path()
    for cluster in member_clusters:
        args = [
            plugin,
            "cluster",
            "generate-resources",
            "--member-cluster",
            cluster,
            "--operator-namespace",
            member_namespace,
        ]
        if workload_namespaces:
            args += ["--workload-namespaces", workload_namespaces]
        if operator_cluster_scoped:
            args += ["--operator-cluster-scoped"]
        if operator_cluster_mongodb_role:
            args += ["--operator-clustermongodbrole"]
        if workload_image_pull_secrets:
            args += ["--workload-image-pull-secrets", workload_image_pull_secrets]
        print(f"Rendering member resources for {cluster}: {' '.join(args)}")
        manifests = subprocess.check_output(args, stderr=subprocess.STDOUT)
        _kubectl_apply_to_context(cluster, manifests)


def generate_and_apply_member_registration(
    member_clusters: List[str],
    operator_namespace: str,
    central_cluster: str,
):
    """For each member cluster, extract its ServiceAccount token and apply the emitted
    `MemberCluster` CR + credential Secret to the central (operator) cluster.

    The command reads the API-server address from the member cluster's kubeconfig context
    (context name == cluster name); the harness's ambient KUBECONFIG already carries
    cluster-reachable addresses (see `configure_multi_cluster_environment`)."""
    plugin = _multi_cluster_plugin_path()
    for cluster in member_clusters:
        args = [
            plugin,
            "cluster",
            "generate-registration",
            "--member-cluster",
            cluster,
            "--member-cluster-context",
            cluster,
            "--operator-namespace",
            operator_namespace,
        ]
        print(f"Generating member registration for {cluster}: {' '.join(args)}")
        manifests = subprocess.check_output(args, stderr=subprocess.STDOUT)
        _kubectl_apply_to_context(central_cluster, manifests)


def configure_multi_cluster_members(
    member_clusters: List[str],
    member_namespace: str,
    operator_namespace: str,
    central_cluster: str,
    workload_namespaces: Optional[str] = None,
    operator_cluster_scoped: bool = False,
    operator_cluster_mongodb_role: bool = False,
    workload_image_pull_secrets: Optional[str] = None,
):
    """Apply member-cluster RBAC to each member cluster, then register each cluster with the
    operator's cluster."""
    generate_and_apply_member_resources(
        member_clusters,
        member_namespace,
        workload_namespaces,
        operator_cluster_scoped,
        operator_cluster_mongodb_role,
        workload_image_pull_secrets,
    )
    generate_and_apply_member_registration(member_clusters, operator_namespace, central_cluster)


def wait_for_registered_member_clusters(
    namespace: str, expected_clusters: set[str], api_client: Optional[client.ApiClient] = None
) -> None:
    """Wait for exactly the expected logical cluster names to report Registered=True."""
    api = client.CustomObjectsApi(api_client=api_client)

    def registered() -> tuple[bool, str]:
        members = api.list_namespaced_custom_object("operator.mongodb.com", "v1", namespace, "memberclusters")["items"]
        names = {
            member["spec"]["clusterName"]
            for member in members
            if any(
                condition["type"] == "Registered"
                and condition["status"] == "True"
                and condition.get("observedGeneration") == member["metadata"]["generation"]
                for condition in member.get("status", {}).get("conditions", [])
            )
        }
        return names == expected_clusters, f"Expected registered clusters {expected_clusters}, found {names}"

    run_periodically(registered, timeout=180, sleep_time=5, msg="member cluster registration")


def register_own_cluster(operator: Operator) -> str:
    """Apply self-registration, wait for the operator pod to load it, and return the cluster name."""
    assert not local_operator(), "Self-registration requires a Kubernetes-managed operator pod"
    _, current_context = config.list_kube_config_contexts()
    assert (
        current_context and current_context["name"] != LEGACY_CENTRAL_CLUSTER_NAME
    ), "Expected a real kubeconfig context"
    cluster = current_context["name"]
    namespace, operator_name = operator.namespace, operator.name
    assert operator_name is not None
    api_client = operator.api_client

    restarts = wait_for_operator_pod_present(namespace, operator_name, api_client=api_client)
    configure_multi_cluster_members([cluster], namespace, namespace, cluster)
    wait_for_operator_pod_restart(namespace, operator_name, restarts, api_client=api_client, retries=180)
    operator.wait_for_operator_ready()
    operator.wait_for_operator_webhook_ready()

    # Make sure the current operator has registered the expected cluster.
    _wait_for_member_cluster_registration_log(operator, cluster)
    return cluster


def _wait_for_member_cluster_registration_log(operator: Operator, cluster: str) -> None:
    registration_message = f'Member cluster "{cluster}" registered'

    def loaded_by_current_operator() -> bool:
        pods = operator.list_operator_pods()
        if len(pods) != 1:
            return False
        logs = KubernetesTester.read_pod_logs(
            operator.namespace, pods[0].metadata.name, operator.name, api_client=operator.api_client
        )
        return registration_message in logs

    run_periodically(
        loaded_by_current_operator, timeout=180, sleep_time=5, msg=f"the current operator to register {cluster}"
    )


def get_api_servers_from_kubeconfig_secret(
    namespace: str,
    secret_name: str,
    secret_cluster_client: kubernetes.client.ApiClient,
    cluster_clients: Dict[str, kubernetes.client.ApiClient],
):
    kubeconfig_secret = read_secret(namespace, secret_name, api_client=secret_cluster_client)
    return get_api_servers_from_pod_kubeconfig(kubeconfig_secret["kubeconfig"], cluster_clients)


def get_api_servers_from_test_pod_kubeconfig(namespace: str, member_cluster_names: List[str]) -> dict[str, str]:
    test_pod_cluster = get_test_pod_cluster_name()
    cluster_clients = get_clients_for_clusters(member_cluster_names)

    return get_api_servers_from_kubeconfig_secret(
        namespace,
        "test-pod-kubeconfig",
        cluster_clients[test_pod_cluster],
        cluster_clients,
    )


def get_test_pod_cluster_name():
    return os.environ["TEST_POD_CLUSTER"]


def create_issuer(
    namespace: str,
    api_client: Optional[client.ApiClient] = None,
    clusterwide: bool = False,
):
    """
    This fixture creates an "Issuer" in the testing namespace. This requires cert-manager to be installed
    in the cluster. The ca-tls.key and ca-tls.crt are the private key and certificates used to generate
    certificates. This is based on a Cert-Manager CA Issuer.
    More info here: https://cert-manager.io/docs/configuration/ca/

    """
    issuer_data = {
        "tls.key": open(_fixture("ca-tls.key")).read(),
        "tls.crt": open(_fixture("ca-tls.crt")).read(),
    }
    secret = client.V1Secret(
        metadata=client.V1ObjectMeta(name="ca-key-pair"),
        string_data=issuer_data,
    )

    try:
        if clusterwide:
            client.CoreV1Api(api_client=api_client).create_namespaced_secret("cert-manager", secret)
        else:
            client.CoreV1Api(api_client=api_client).create_namespaced_secret(namespace, secret)
    except client.rest.ApiException as e:
        if e.status == 409:
            print("ca-key-pair already exists")
        else:
            raise e

    from kubetester.certs import ClusterIssuer, Issuer

    # And then creates the Issuer
    if clusterwide:
        issuer = ClusterIssuer(name="ca-issuer", namespace="")
    else:
        issuer = Issuer(name="ca-issuer", namespace=namespace)

    issuer["spec"] = {"ca": {"secretName": "ca-key-pair"}}
    issuer.api = kubernetes.client.CustomObjectsApi(api_client=api_client)

    try:
        issuer.create().block_until_ready()
    except client.rest.ApiException as e:
        if e.status == 409:
            print("issuer already exists")
        else:
            raise e

    return "ca-issuer"


def local_operator():
    """Checks if the current test run should assume that the operator is running locally, i.e. not in a pod."""
    return os.getenv("LOCAL_OPERATOR", "") == "true"


def pod_names(replica_set_name: str, replica_set_members: int) -> list[str]:
    """List of pod names for given replica set name."""
    return [f"{replica_set_name}-{i}" for i in range(0, replica_set_members)]


def is_member_cluster(cluster_name: Optional[str] = None) -> bool:
    if cluster_name is not None and cluster_name != LEGACY_CENTRAL_CLUSTER_NAME:
        return True
    return False


def default_external_domain() -> str:
    """Default external domain used for testing LoadBalancers on Kind."""
    return "mongodb.interconnected"


def external_domain_fqdns(
    replica_set_name: str,
    replica_set_members: int,
    external_domain: str = default_external_domain(),
) -> list[str]:
    """Builds list of hostnames for given replica set when connecting to it using external domain."""
    return [f"{pod_name}.{external_domain}" for pod_name in pod_names(replica_set_name, replica_set_members)]


def update_coredns_hosts(
    host_mappings: list[tuple[str, str]],
    cluster_name: Optional[str] = None,
    api_client: Optional[kubernetes.client.ApiClient] = None,
    additional_rules: Optional[list[str]] = None,
):
    """Updates kube-system/coredns config map with given host_mappings."""

    mapping_indent = " " * 7
    mapping_string = "\n".join(
        [f"{mapping_indent}{host_mapping[0]} {host_mapping[1]}" for host_mapping in host_mappings]
    )

    additional_rules_string = None
    if additional_rules is not None:
        additional_rules_indent = " " * 4
        additional_rules_string = "\n" + "\n".join(
            [f"{additional_rules_indent}{additional_rule}" for additional_rule in additional_rules]
        )

    config_data = {"Corefile": coredns_config("interconnected", mapping_string, additional_rules_string)}

    if cluster_name is None:
        cluster_name = LEGACY_CENTRAL_CLUSTER_NAME

    print(f"Updating coredns for cluster: {cluster_name} with the following hosts list: {host_mappings}")
    update_configmap("kube-system", "coredns", config_data, api_client=api_client)


def coredns_config(tld: str, mappings: str, additional_rules: Optional[str] = None):
    """Returns coredns config map data with mappings inserted."""
    return f"""
.:53 {{
    errors
    health {{
       lameduck 5s
    }}
    ready
    kubernetes cluster.local in-addr.arpa ip6.arpa {{
       pods insecure
       fallthrough in-addr.arpa ip6.arpa
       ttl 30
    }}
    prometheus :9153
    forward . /etc/resolv.conf {{
       max_concurrent 1000
    }}
    cache 30
    loop
    reload
    loadbalance
    debug{additional_rules or ""}
    hosts /etc/coredns/customdomains.db   {tld} {{
{mappings}
       ttl 10
       reload 1m
       fallthrough
    }}
}}
"""


def _om_project_ids_from_cr_status() -> str:
    """Returns the Ops Manager project IDs recorded in the namespace's MongoDB resources."""
    try:
        response = client.CustomObjectsApi(api_client=get_central_cluster_client()).list_namespaced_custom_object(
            group="mongodb.com", version="v1", namespace=os.environ.get("NAMESPACE"), plural="mongodb"
        )
    except Exception as e:
        logging.debug(f"Failed to list MongoDB resources: {e}")
        return ""

    project_ids: list[str] = []
    for resource in response.get("items", []):
        project_id = (resource.get("status") or {}).get("projectId")
        if project_id and project_id not in project_ids:
            project_ids.append(project_id)

    return ",".join(project_ids)


@hookimpl(tryfirst=True)
def pytest_sessionfinish(session, exitstatus):
    project_id = os.environ.get("OM_PROJECT_ID", "") or _om_project_ids_from_cr_status()
    if project_id:
        base_url = os.environ.get("OM_HOST")
        if base_url is None:
            return
        user = os.environ.get("OM_USER")
        key = os.environ.get("OM_API_KEY")
        ids = project_id.split(",")
        for project_id in ids:
            try:
                tester = OMTester(
                    OMContext(
                        base_url=base_url,
                        public_key=key,
                        project_id=project_id,
                        user=user,
                    )
                )

                # let's only access om if its healthy and around.
                status_code, _ = tester.request_health(base_url)
                if status_code == HTTPStatus.OK:
                    ev = tester.get_project_events().json()["results"]
                    with open(f"/tmp/diagnostics/{project_id}-events.json", "w", encoding="utf-8") as f:
                        json.dump(ev, f, ensure_ascii=False, indent=4)

                    if exitstatus != 0:
                        try:
                            automation_config_tester = tester.get_automation_config_tester()
                            automation_config = automation_config_tester.automation_config
                            if not automation_config:
                                continue

                            # Remove mongoDbVersions field as it's too large
                            if "mongoDbVersions" in automation_config:
                                del automation_config["mongoDbVersions"]

                            with open(
                                f"/tmp/diagnostics/{project_id}-automation-config.json", "w", encoding="utf-8"
                            ) as f:
                                json.dump(automation_config, f, ensure_ascii=False, indent=4)

                            logging.info(f"Saved automation config for project {project_id}")
                        except Exception as e:
                            logging.warning(f"Failed to collect automation config for project {project_id}: {e}")
                else:
                    logging.info("om is not healthy - not collecting events information")

            except Exception:
                continue


def install_multi_cluster_operator_cluster_scoped(
    watch_namespaces: list[str],
    namespace: str = get_namespace(),
    central_cluster_name: str = get_central_cluster_name(),
    central_cluster_client: client.ApiClient = get_central_cluster_client(),
    multi_cluster_operator_installation_config: Optional[dict[str, str]] = None,
    member_cluster_clients: Optional[list[MultiClusterClient]] = None,
    cluster_clients: Optional[dict[str, kubernetes.client.ApiClient]] = None,
    member_cluster_names: Optional[list[str]] = None,
) -> Operator:
    if multi_cluster_operator_installation_config is None:
        multi_cluster_operator_installation_config = get_multi_cluster_operator_installation_config(namespace).copy()
    if member_cluster_clients is None:
        member_cluster_clients = get_member_cluster_clients().copy()
    if cluster_clients is None:
        cluster_clients = get_cluster_clients().copy()
    if member_cluster_names is None:
        member_cluster_names = get_member_cluster_names().copy()

    print(
        f"Installing multi cluster operator in context: {central_cluster_name} and with watched namespaces: {watch_namespaces}"
    )
    os.environ["HELM_KUBECONTEXT"] = central_cluster_name
    member_cluster_namespaces = ",".join(watch_namespaces)

    return _install_multi_cluster_operator(
        namespace,
        multi_cluster_operator_installation_config,
        central_cluster_client,
        member_cluster_clients,
        {
            "operator.name": MULTI_CLUSTER_OPERATOR_NAME,
            "operator.watchNamespace": member_cluster_namespaces,
        },
        central_cluster_name,
        configure_member_clusters=member_cluster_names,
        member_clusters_workload_namespaces=member_cluster_namespaces,
    )


def wait_for_primary(mdb_client, timeout=500):
    """
    Waits until a primary node is elected before proceeding with database operations.
    This prevents unnecessary timeouts during restore actions (they will just fail otherwise).
    """
    start_time = time.time()
    while time.time() - start_time < timeout:
        try:
            status = mdb_client.admin.command("replSetGetStatus")
            primary = [m for m in status["members"] if m["stateStr"] == "PRIMARY"]
            if primary:
                print(f"✅ Primary node detected: {primary[0]['name']}")
                return True
        except Exception as e:
            print(f"⏳ Waiting for primary election... Error: {e}")
        time.sleep(5)
    raise Exception("❌ No primary found within timeout")


def assert_data_got_restored(test_data, collection1, collection2=None, timeout=300):
    """The data in the db has been restored to the initial state. Note, that this happens eventually - so
    we need to loop for some time (usually takes 60 seconds max). This is different from restoring from a
    specific snapshot (see the previous class) where the FINISHED restore job means the data has been restored.
    For PIT restores FINISHED just means the job has been created and the agents will perform restore eventually
    """
    print("\nWaiting until the db data is restored")
    start_time = time.time()
    last_error = None

    while True:
        elapsed_time = time.time() - start_time
        if elapsed_time > timeout:
            logger.debug("\nExisting data in MDB: {}".format(list(collection1.find())))
            if collection2 is not None:
                logger.debug("\nExisting data in MDB: {}".format(list(collection2.find())))
            raise AssertionError(
                f"The data hasn't been restored in {timeout // 60} minutes! Last assertion error was: {last_error}"
            )

        try:
            records = list(collection1.find())
            assert records == [test_data]

            if collection2 is not None:
                records = list(collection2.find())
                assert records == [test_data]

            return
        except AssertionError as e:
            logger.debug(f"assertionError while asserting data got restored: {e}")
            last_error = e
            pass
        except ServerSelectionTimeoutError:
            # The mongodb driver complains with `No replica set members
            # match selector "Primary()",` This could be related with DNS
            # not being functional, or the database going through a
            # re-election process. Let's give it another chance to succeed.
            logger.debug(f"ServerSelectionTimeoutError, are we going through a re-election?")
            pass
        except Exception as e:
            # We ignore Exception as there is usually a blip in connection (backup restore
            # results in reelection or whatever)
            # "Connection reset by peer" or "not master and slaveOk=false"
            logger.error("Exception happened while waiting for db data restore: %s", e)
            # this is definitely the sign of a problem - no need continuing as each connection times out
            # after many minutes
            if "Connection refused" in str(e):
                raise e

        time.sleep(1)  # Sleep for a short duration before the next check


def verify_pvc_expanded(
    first_data_pvc_name,
    first_journal_pvc_name,
    first_logs_pvc_name,
    namespace,
    resized_storage_size,
    initial_storage_size,
):
    data_pvc = client.CoreV1Api().read_namespaced_persistent_volume_claim(first_data_pvc_name, namespace)
    assert data_pvc.status.capacity["storage"] == resized_storage_size
    journal_pvc = client.CoreV1Api().read_namespaced_persistent_volume_claim(first_journal_pvc_name, namespace)
    assert journal_pvc.status.capacity["storage"] == resized_storage_size
    logs_pvc = client.CoreV1Api().read_namespaced_persistent_volume_claim(first_logs_pvc_name, namespace)
    assert logs_pvc.status.capacity["storage"] == initial_storage_size


def read_deployment_state(
    resource_name: str, namespace: str, api_client: Optional[kubernetes.client.ApiClient] = None
) -> dict[str, Any]:
    deployment_state_cm = read_configmap(
        namespace,
        f"{resource_name}-state",
        api_client=api_client,
    )
    state = json.loads(deployment_state_cm["state"])
    return state
