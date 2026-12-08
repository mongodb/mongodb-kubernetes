"""
E2E test for MongoDBSearch TLS certificate warnings (RS external source, managed LB).

The mongot certificate is issued from a CA the source CA bundle does not contain, and the Envoy
server certificate lacks the route SNI. The operator reports both in status.warnings; once the
certificates are reissued correctly the warnings clear and $search works.
"""

from kubetester.certs import Certificate, Issuer
from kubetester.mongodb import MongoDB
from kubetester.mongodb_search import MongoDBSearch
from kubetester.mongodb_user import MongoDBUser
from kubetester.omtester import skip_if_cloud_manager
from kubetester.phase import Phase
from pytest import fixture, mark
from tests import test_logger
from tests.common.mongodb_tools_pod import mongodb_tools_pod
from tests.common.search import search_resource_names
from tests.common.search.rs_search_helper import (
    create_rs_lb_certificates,
    create_rs_search_tls_cert,
    get_rs_search_tester,
)
from tests.common.search.search_deployment_helper import SearchDeploymentHelper
from tests.common.search.sharded_search_helper import (
    create_issuer_ca,
    verify_text_search_query,
)
from tests.conftest import get_default_operator
from tests.search.om_deployment import get_ops_manager

logger = test_logger.get_test_logger(__name__)

ADMIN_USER_NAME = "mdb-admin-user"
ADMIN_USER_PASSWORD = "mdb-admin-user-pass"

MONGOT_USER_NAME = "search-sync-source"
MONGOT_USER_PASSWORD = "search-sync-source-user-password"

USER_NAME = "mdb-user"
USER_PASSWORD = "mdb-user-pass"

ENVOY_PROXY_PORT = 27028

MDB_RESOURCE_NAME = "mdb-rs-tls-warn"
MDBS_RESOURCE_NAME = "mdb-rs-tls-warn-search"
RS_MEMBERS = 3

MDBS_TLS_CERT_PREFIX = "certs"
CA_CONFIGMAP_NAME = f"{MDB_RESOURCE_NAME}-ca"

OTHER_CA_ISSUER = "other-ca-issuer"


def tls_warnings(mdbs: MongoDBSearch) -> list[str]:
    return [w for w in mdbs.get_status_warnings() if w.startswith("TLS:")]


@fixture(scope="module")
def ca_configmap(issuer_ca_filepath: str, namespace: str) -> str:
    return create_issuer_ca(issuer_ca_filepath, namespace, CA_CONFIGMAP_NAME)


@fixture(scope="module")
def other_ca_issuer(cert_manager: str, namespace: str) -> str:
    """A CA issuer whose self-signed root is not in the source CA bundle."""
    selfsigned = Issuer(name="other-ca-selfsigned", namespace=namespace)
    selfsigned["spec"] = {"selfSigned": {}}
    # A self-signed Issuer never gets the KeyPairVerified condition block_until_ready waits for.
    selfsigned.create()

    ca = Certificate(namespace=namespace, name="other-ca")
    ca["spec"] = {
        "isCA": True,
        "commonName": "other-ca",
        "secretName": "other-ca-secret",
        "issuerRef": {"name": "other-ca-selfsigned"},
        "dnsNames": ["other-ca.example.com"],
    }
    ca.create().block_until_ready()

    issuer = Issuer(name=OTHER_CA_ISSUER, namespace=namespace)
    issuer["spec"] = {"ca": {"secretName": "other-ca-secret"}}
    issuer.create().block_until_ready()
    return OTHER_CA_ISSUER


@fixture(scope="module")
def helper(namespace: str) -> SearchDeploymentHelper:
    return SearchDeploymentHelper(
        namespace=namespace,
        mdb_resource_name=MDB_RESOURCE_NAME,
        mdbs_resource_name=MDBS_RESOURCE_NAME,
        ca_configmap_name=CA_CONFIGMAP_NAME,
    )


@fixture(scope="module")
def mdb(namespace: str, ca_configmap: str, helper: SearchDeploymentHelper) -> MongoDB:
    proxy_host = search_resource_names.proxy_service_host(MDBS_RESOURCE_NAME, namespace, ENVOY_PROXY_PORT)
    return helper.create_rs_mdb(set_tls=True, mongot_host=proxy_host)


@fixture(scope="module")
def mdbs(namespace: str, mdb: MongoDB, helper: SearchDeploymentHelper) -> MongoDBSearch:
    return helper.mdbs_for_ext_rs_source(
        mongot_user_name=MONGOT_USER_NAME,
        lb_mode="Managed",
        replicas=2,
    )


@fixture(scope="module")
def admin_user(helper: SearchDeploymentHelper) -> MongoDBUser:
    return helper.admin_user_resource(ADMIN_USER_NAME)


@fixture(scope="module")
def user(helper: SearchDeploymentHelper) -> MongoDBUser:
    return helper.user_resource(USER_NAME)


@fixture(scope="module")
def mongot_user(helper: SearchDeploymentHelper, mdbs: MongoDBSearch) -> MongoDBUser:
    return helper.mongot_user_resource(mdbs.name, MONGOT_USER_NAME)


@mark.e2e_search_tls_cert_warnings
def test_install_operator(namespace: str, operator_installation_config: dict[str, str]):
    operator = get_default_operator(namespace, operator_installation_config=operator_installation_config)
    operator.wait_for_operator_ready()


@mark.e2e_search_tls_cert_warnings
@skip_if_cloud_manager
def test_create_ops_manager(namespace: str):
    ops_manager = get_ops_manager(namespace)
    assert ops_manager is not None
    ops_manager.update()
    ops_manager.om_status().assert_reaches_phase(Phase.Running, timeout=1200)
    ops_manager.appdb_status().assert_reaches_phase(Phase.Running, timeout=600)


@mark.e2e_search_tls_cert_warnings
def test_install_tls_certificates(helper: SearchDeploymentHelper, mdb: MongoDB, issuer: str):
    helper.install_rs_tls_certificates(issuer, members=RS_MEMBERS)


@mark.e2e_search_tls_cert_warnings
def test_create_database_resource(mdb: MongoDB):
    mdb.update()
    mdb.assert_reaches_phase(Phase.Running, timeout=300)


@mark.e2e_search_tls_cert_warnings
def test_create_users(
    helper: SearchDeploymentHelper,
    admin_user: MongoDBUser,
    user: MongoDBUser,
    mongot_user: MongoDBUser,
    mdb: MongoDB,
):
    helper.deploy_users(
        admin_user,
        ADMIN_USER_PASSWORD,
        user,
        USER_PASSWORD,
        mongot_user,
        MONGOT_USER_PASSWORD,
    )


@mark.e2e_search_tls_cert_warnings
def test_create_bad_certificates(namespace: str, issuer: str, other_ca_issuer: str):
    create_rs_search_tls_cert(namespace, other_ca_issuer, MDBS_RESOURCE_NAME, MDBS_TLS_CERT_PREFIX)
    create_rs_lb_certificates(
        namespace,
        issuer,
        MDBS_RESOURCE_NAME,
        MDBS_TLS_CERT_PREFIX,
        server_hostnames=["wrong.example.com"],
    )


@mark.e2e_search_tls_cert_warnings
def test_create_search_resource(mdbs: MongoDBSearch):
    mdbs.update()


@mark.e2e_search_tls_cert_warnings
def test_tls_warnings_reported(namespace: str, mdbs: MongoDBSearch):
    mongot_secret = search_resource_names.mongot_tls_cert_name(MDBS_RESOURCE_NAME, MDBS_TLS_CERT_PREFIX)
    envoy_secret = search_resource_names.lb_server_cert_name(MDBS_RESOURCE_NAME, MDBS_TLS_CERT_PREFIX)
    envoy_sni = search_resource_names.mc_proxy_svc_fqdn(MDBS_RESOURCE_NAME, namespace, 0)

    def has_expected_warnings(s: MongoDBSearch) -> bool:
        warnings = tls_warnings(s)
        logger.info(f"MongoDBSearch TLS warnings: {warnings}")
        mongot = any(
            f"mongot server certificate in Secret {namespace}/{mongot_secret}" in w
            and "is not signed by any CA in the trusted CA bundle" in w
            for w in warnings
        )
        envoy = any(
            f"Envoy server certificate in Secret {namespace}/{envoy_secret}" in w and f'missing name "{envoy_sni}"' in w
            for w in warnings
        )
        return mongot and envoy

    mdbs.wait_for(has_expected_warnings, timeout=600, should_raise=True, name="tls_warnings_reported")


@mark.e2e_search_tls_cert_warnings
def test_reissue_certificates(namespace: str, issuer: str):
    create_rs_search_tls_cert(namespace, issuer, MDBS_RESOURCE_NAME, MDBS_TLS_CERT_PREFIX)
    create_rs_lb_certificates(namespace, issuer, MDBS_RESOURCE_NAME, MDBS_TLS_CERT_PREFIX)


@mark.e2e_search_tls_cert_warnings
def test_tls_warnings_cleared(mdbs: MongoDBSearch):
    # Phase does not track warnings, so wait for them to clear before the Running assert checks them once.
    mdbs.wait_for(lambda s: not tls_warnings(s), timeout=600, should_raise=True, name="tls_warnings_cleared")
    mdbs.assert_reaches_phase(Phase.Running, timeout=600)


@mark.e2e_search_tls_cert_warnings
def test_wait_for_database_ready(mdb: MongoDB):
    mdb.assert_reaches_phase(Phase.Running, timeout=600)


@mark.e2e_search_tls_cert_warnings
def test_deploy_tools_pod(tools_pod: mongodb_tools_pod.ToolsPod):
    logger.info(f"Tools pod {tools_pod.pod_name} is ready")


@mark.e2e_search_tls_cert_warnings
def test_restore_sample_database(mdb: MongoDB, tools_pod: mongodb_tools_pod.ToolsPod):
    search_tester = get_rs_search_tester(mdb, ADMIN_USER_NAME, ADMIN_USER_PASSWORD, use_ssl=True)
    search_tester.mongorestore_from_url(
        archive_url="https://atlas-education.s3.amazonaws.com/sample_mflix.archive",
        ns_include="sample_mflix.*",
        tools_pod=tools_pod,
    )


@mark.e2e_search_tls_cert_warnings
def test_create_search_index(mdb: MongoDB):
    search_tester = get_rs_search_tester(mdb, USER_NAME, USER_PASSWORD, use_ssl=True)
    search_tester.create_search_index("sample_mflix", "movies")
    search_tester.wait_for_search_indexes_ready("sample_mflix", "movies", timeout=300)


@mark.e2e_search_tls_cert_warnings
def test_execute_text_search_query(mdb: MongoDB):
    search_tester = get_rs_search_tester(mdb, USER_NAME, USER_PASSWORD, use_ssl=True)
    verify_text_search_query(search_tester)
