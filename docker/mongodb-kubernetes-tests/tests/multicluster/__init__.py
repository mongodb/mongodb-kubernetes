import os
from typing import Dict, List, NamedTuple, Optional

from kubetester.create_or_replace_from_yaml import create_or_replace_from_yaml
from kubetester.helm import helm_template
from kubetester.multicluster_client import MultiClusterClient
from tests import test_logger
from tests.constants import LOCAL_HELM_CHART_DIR

logger = test_logger.get_test_logger(__name__)


class MemberClusterRBACNames(NamedTuple):
    operator_role: str
    operator_role_binding: str
    telemetry_cluster_role: str
    telemetry_cluster_role_binding: str
    clustermongodbrole_cluster_role: str
    clustermongodbrole_cluster_role_binding: str


def member_cluster_rbac_names(operator_namespace: str) -> MemberClusterRBACNames:
    return MemberClusterRBACNames(
        operator_role=f"mck-member-role-{operator_namespace}",
        operator_role_binding=f"mck-member-role-{operator_namespace}-binding",
        telemetry_cluster_role=f"mck-member-telemetry-{operator_namespace}",
        telemetry_cluster_role_binding=f"mck-member-telemetry-{operator_namespace}-binding",
        clustermongodbrole_cluster_role=f"mck-member-clustermongodbrole-{operator_namespace}",
        clustermongodbrole_cluster_role_binding=f"mck-member-clustermongodbrole-{operator_namespace}-binding",
    )


def prepare_multi_cluster_namespaces(
    namespace: str,
    multi_cluster_operator_installation_config: Dict[str, str],
    member_cluster_clients: List[MultiClusterClient],
    central_cluster_name: str,
    skip_central_cluster: bool = True,
    helm_chart_path=LOCAL_HELM_CHART_DIR,
    helm_chart_version: Optional[str] = None,
):
    """create a new namespace and configures all necessary service accounts there"""

    helm_args = multi_cluster_operator_installation_config
    logger.debug("Applying the following template to member clusters:")
    yaml_file = helm_template(
        helm_args=helm_args,
        templates="templates/database-roles.yaml",
        helm_options=[f"--namespace {namespace}"],
        helm_chart_path=helm_chart_path,
        version=helm_chart_version,
    )
    # create database roles in member clusters.
    for mcc in member_cluster_clients:
        if skip_central_cluster and mcc.cluster_name == central_cluster_name:
            continue
        create_or_replace_from_yaml(mcc.api_client, yaml_file)
    os.remove(yaml_file)
