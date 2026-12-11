"""Deploys the metrics forwarder tap (tap_server.py) into the test namespace and reads back
what it recorded. The metrics forwarder is pointed at the tap through the HTTP_PROXY variable
of its container, set with the MongoDBSearch metricsForwarder Deployment override, so the
collector configuration and the Ops Manager it reports to stay exactly as in production."""

import os
import platform
import urllib.parse
from pathlib import Path
from typing import Optional

import requests
from kubernetes import client
from kubetester import create_or_update_configmap, get_pod_when_ready
from kubetester.kubetester import ensure_nested_objects
from kubetester.mongodb_search import MongoDBSearch
from tests import test_logger
from tests.common.search.metrics_forwarder_tap.otlp import RecordedExport

logger = test_logger.get_test_logger(__name__)

TAP_NAME = "metrics-tap"
TAP_PORT = 8080
TAP_SERVER_SOURCE = Path(__file__).with_name("tap_server.py")
METRICS_FORWARDER_CONTAINER_NAME = "metrics-forwarder"


def tap_image() -> str:
    """The tap only needs the Python standard library, so it runs on the base image of the
    tests image at the tests' own Python version. METRICS_TAP_IMAGE overrides it, e.g. for a
    mirror registry."""
    return os.environ.get("METRICS_TAP_IMAGE") or (
        f"public.ecr.aws/docker/library/python:{platform.python_version()}-slim"
    )


def upstream_authority(base_url: str) -> str:
    """Returns the host:port the tap must allow for the Ops Manager at base_url. The tap only
    sees plain HTTP: an https Ops Manager would be reached through an opaque CONNECT tunnel."""
    parsed = urllib.parse.urlsplit(base_url)
    if parsed.scheme != "http" or not parsed.hostname:
        raise ValueError(f"the metrics tap can only record exports to a plain http Ops Manager, got {base_url!r}")
    return f"{parsed.hostname}:{parsed.port or 80}"


class MetricsTap:
    """The tap Pod, its Service and a reader for its management API.

    base_url defaults to the Service's cluster DNS name, which the e2e tests reach directly
    because they run inside the cluster."""

    def __init__(
        self,
        namespace: str,
        upstream_base_url: str | None,
        base_url: Optional[str] = None,
        api_client: Optional[client.ApiClient] = None,
    ):
        self.namespace = namespace
        if not upstream_base_url:
            raise ValueError(f"Ops Manager in {namespace} has not reported its base URL")
        self.upstream = upstream_authority(upstream_base_url)
        self.proxy_url = f"http://{TAP_NAME}.{namespace}.svc.cluster.local:{TAP_PORT}"
        self.base_url = base_url or self.proxy_url
        self.api_client = api_client

    def deploy(self) -> "MetricsTap":
        create_or_update_configmap(
            self.namespace,
            TAP_NAME,
            {"tap_server.py": TAP_SERVER_SOURCE.read_text()},
            api_client=self.api_client,
        )
        core = client.CoreV1Api(api_client=self.api_client)
        for create, body in (
            (core.create_namespaced_pod, self._pod()),
            (core.create_namespaced_service, self._service()),
        ):
            try:
                create(namespace=self.namespace, body=body)
            except client.exceptions.ApiException as e:
                if e.status != 409:
                    raise
        if get_pod_when_ready(self.namespace, f"app={TAP_NAME}", api_client=self.api_client, default_retry=180) is None:
            raise TimeoutError(f"timed out waiting for the {TAP_NAME} pod in {self.namespace}")
        logger.info(f"{TAP_NAME} is ready, recording exports to {self.upstream}")
        return self

    def _pod(self) -> client.V1Pod:
        return client.V1Pod(
            metadata=client.V1ObjectMeta(name=TAP_NAME, labels={"app": TAP_NAME}),
            spec=client.V1PodSpec(
                containers=[
                    client.V1Container(
                        name=TAP_NAME,
                        image=tap_image(),
                        command=["python", "-u", "/opt/tap/tap_server.py"],
                        env=[
                            client.V1EnvVar(name="TAP_PORT", value=str(TAP_PORT)),
                            client.V1EnvVar(name="TAP_ALLOWED_UPSTREAMS", value=self.upstream),
                            client.V1EnvVar(name="PYTHONDONTWRITEBYTECODE", value="1"),
                        ],
                        ports=[client.V1ContainerPort(name="http", container_port=TAP_PORT)],
                        readiness_probe=client.V1Probe(
                            http_get=client.V1HTTPGetAction(path="/_tap/health", port=TAP_PORT),
                            period_seconds=5,
                        ),
                        resources=client.V1ResourceRequirements(
                            requests={"cpu": "50m", "memory": "64Mi"},
                            limits={"cpu": "500m", "memory": "256Mi"},
                        ),
                        security_context=client.V1SecurityContext(
                            allow_privilege_escalation=False,
                            capabilities=client.V1Capabilities(drop=["ALL"]),
                            read_only_root_filesystem=True,
                        ),
                        volume_mounts=[
                            client.V1VolumeMount(name="tap-server", mount_path="/opt/tap", read_only=True),
                            client.V1VolumeMount(name="tmp", mount_path="/tmp"),
                        ],
                    )
                ],
                security_context=client.V1PodSecurityContext(
                    run_as_non_root=True,
                    run_as_user=2000,
                    seccomp_profile=client.V1SeccompProfile(type="RuntimeDefault"),
                ),
                volumes=[
                    client.V1Volume(name="tap-server", config_map=client.V1ConfigMapVolumeSource(name=TAP_NAME)),
                    client.V1Volume(name="tmp", empty_dir=client.V1EmptyDirVolumeSource()),
                ],
            ),
        )

    def _service(self) -> client.V1Service:
        return client.V1Service(
            metadata=client.V1ObjectMeta(name=TAP_NAME, labels={"app": TAP_NAME}),
            spec=client.V1ServiceSpec(
                selector={"app": TAP_NAME},
                ports=[client.V1ServicePort(name="http", port=TAP_PORT, target_port=TAP_PORT)],
            ),
        )

    def _get(self, path: str, **params) -> dict:
        response = requests.get(f"{self.base_url}{path}", params=params, timeout=30)
        response.raise_for_status()
        return response.json()

    def health(self) -> dict:
        return self._get("/_tap/health")

    def calls(self) -> list[dict]:
        """Proxied requests that were not OTLP metric exports, including rejected ones."""
        return self._get("/_tap/calls")["calls"]

    def exports(self, after: int = 0) -> list[RecordedExport]:
        """All retained exports with a sequence number greater than after."""
        exports: list[RecordedExport] = []
        while True:
            page = self._get("/_tap/exports", after=after, limit=100)
            if not page["exports"]:
                return exports
            exports.extend(RecordedExport.from_tap(raw) for raw in page["exports"])
            after = exports[-1].seq

    def last_seq(self) -> int:
        return self.health()["last_seq"]


def apply_proxy_override(mdbs: MongoDBSearch, proxy_url: str):
    """Sets HTTP_PROXY on the metrics forwarder container through the MongoDBSearch Deployment
    override. Go's HTTP client only proxies http:// requests through HTTP_PROXY, so the OTLP
    exports to Ops Manager go through the tap while the Prometheus scrapes (which ignore the
    proxy environment) and the HTTPS Kubernetes API calls do not."""
    ensure_nested_objects(mdbs, ["spec", "observability", "metricsForwarder", "deployment", "spec", "template", "spec"])
    pod_spec = mdbs["spec"]["observability"]["metricsForwarder"]["deployment"]["spec"]["template"]["spec"]
    containers = pod_spec.setdefault("containers", [])
    container = next((c for c in containers if c.get("name") == METRICS_FORWARDER_CONTAINER_NAME), None)
    proxy_env = {"name": "HTTP_PROXY", "value": proxy_url}
    if container is None:
        containers.append({"name": METRICS_FORWARDER_CONTAINER_NAME, "env": [proxy_env]})
    else:
        env = [e for e in container.get("env", []) if e.get("name") != "HTTP_PROXY"]
        container["env"] = [*env, proxy_env]


def assert_forwarder_uses_proxy(namespace: str, deployment_name: str, proxy_url: str):
    """The override must have reached the operator-built Deployment."""
    deployment = client.AppsV1Api().read_namespaced_deployment(deployment_name, namespace)
    container = next(c for c in deployment.spec.template.spec.containers if c.name == METRICS_FORWARDER_CONTAINER_NAME)
    env = {e.name: e.value for e in container.env or []}
    assert env.get("HTTP_PROXY") == proxy_url, f"{deployment_name} {METRICS_FORWARDER_CONTAINER_NAME} env: {env}"
