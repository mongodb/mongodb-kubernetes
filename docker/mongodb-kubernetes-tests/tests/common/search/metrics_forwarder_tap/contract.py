"""What the search metrics forwarder must send to Ops Manager, checked on the exports the
metrics tap recorded.

The catalog is pinned from what otel/opentelemetry-collector-contrib 0.165.0 exported for mongot
1.70.1 and is kept independent of controllers/searchcontroller/metrics_forwarder_otel_config.yaml.tmpl,
so a change to the collector pipeline fails these tests instead of silently changing what Ops
Manager ingests. Ops Manager only ingests Gauges and Sums, drops metric names it does not know
and identifies hosts by the mongodb.opsmanager.* resource attributes."""

import hashlib
import re
import time
from collections import defaultdict
from dataclasses import dataclass
from typing import Callable, Optional

from kubernetes import client
from kubetester.kubetester import run_periodically
from kubetester.mongodb_search import MongoDBSearch
from tests import test_logger
from tests.common.search.metrics_forwarder_tap.otlp import GAUGE, SUM, MetricRecord, RecordedExport
from tests.common.search.metrics_forwarder_tap.tap import TAP_NAME, MetricsTap

logger = test_logger.get_test_logger(__name__)

MONGOT_GRPC_PORT = 27028
RESTARTS = "k8s.container.restarts"
HOST_ID = "mongodb.opsmanager.host.id"
HOST_NAME = "mongodb.opsmanager.host.name"
HOST_MEMORY_SIZE = "mongodb.opsmanager.host.memory.size"
SHARD_NAME = "mongodb.opsmanager.shard.name"

# The forwarder scrapes every 60s and batches for up to 30s, so each mongot host shows up in
# the exports of any window this long.
EXPORT_PERIOD_SECONDS = 90
# The trailing window of exports whose hosts must match the expected ones, with some slack.
HOST_WINDOW_SECONDS = EXPORT_PERIOD_SECONDS + 30
POLL_SECONDS = 15


@dataclass(frozen=True)
class MetricShape:
    kind: str | None
    monotonic: Optional[bool] = None
    # None leaves the temporality unchecked.
    temporality: Optional[str] = None
    point_attributes: frozenset[str] = frozenset()
    # Per-index data points carry mongot's own index labels on top of point_attributes.
    per_index: bool = False

    def describe(self) -> str:
        if self.kind != SUM:
            return str(self.kind)
        return " ".join(filter(None, ["monotonic" if self.monotonic else "non-monotonic", self.temporality, "sum"]))


GAUGE_SHAPE = MetricShape(GAUGE)
COUNTER_SHAPE = MetricShape(SUM, monotonic=True, temporality="cumulative")
LATENCY_MAX_SHAPE = MetricShape(GAUGE, point_attributes=frozenset({"timeUnit"}))
# The average is computed from the deltas of two scrapes and leaves the collector as a
# non-monotonic Sum with AGGREGATION_TEMPORALITY_UNSPECIFIED, so its temporality is not pinned.
LATENCY_AVG_SHAPE = MetricShape(SUM, monotonic=False, point_attributes=frozenset({"timeUnit"}))
INDEX_ATTRIBUTES = ("indexId_logString", "generationId_logString")


def _per_index(kind: str = GAUGE, *extra_attributes: str) -> MetricShape:
    monotonic, temporality = (True, "cumulative") if kind == SUM else (None, None)
    return MetricShape(kind, monotonic, temporality, frozenset((*INDEX_ATTRIBUTES, *extra_attributes)), per_index=True)


METRICS: dict[str, MetricShape] = {
    RESTARTS: GAUGE_SHAPE,
    "process.uptime": GAUGE_SHAPE,
    "mongot.process.cpu.normalized": MetricShape(GAUGE, point_attributes=frozenset({"Scope"})),
    "mongot.jvm.memory.heap.used": GAUGE_SHAPE,
    "mongot.jvm.memory.heap.max": GAUGE_SHAPE,
    "mongot.jvm.gc.pause.max.seconds": GAUGE_SHAPE,
    "mongot.system.disk.space.data.path.percent.used": GAUGE_SHAPE,
    "mongot.health.index_manager_state": GAUGE_SHAPE,
    "mongot.health.index_manager_state.failed": GAUGE_SHAPE,
    "mongot.health.index_manager_state.failed_exceeded": GAUGE_SHAPE,
    "mongot.index.size.bytes": GAUGE_SHAPE,
    "mongot.index.lucene.docs": GAUGE_SHAPE,
    "mongot.index.segment.count": GAUGE_SHAPE,
    "mongot.indexStats.size.bytes": _per_index(),
    "mongot.indexStats.replication.lag.ms": _per_index(GAUGE, "indexType"),
    "mongot.indexStats.segment.count": _per_index(),
    "mongot.indexStats.status.code": _per_index(GAUGE, "status"),
    "mongot.indexStats.resync.exceptions": _per_index(),
    "mongot.indexStats.initial.sync.exceptions": _per_index(SUM),
    "mongot.query.total": COUNTER_SHAPE,
    "mongot.query.failed.total": COUNTER_SHAPE,
    "mongot.query.latency.max": LATENCY_MAX_SHAPE,
    "mongot.query.latency.avg": LATENCY_AVG_SHAPE,
    "mongot.query.vector_search.total": COUNTER_SHAPE,
    "mongot.query.vector_search.failed.total": COUNTER_SHAPE,
    "mongot.query.vector_search.latency.max": LATENCY_MAX_SHAPE,
    "mongot.query.vector_search.latency.avg": LATENCY_AVG_SHAPE,
}

# What every mongot host must report once it is running, once it has search indexes and once
# it has answered text and vector queries. mongot.jvm.gc.pause.max.seconds is allowed but never
# required.
IDLE_METRICS = frozenset(
    {
        RESTARTS,
        "process.uptime",
        "mongot.process.cpu.normalized",
        "mongot.jvm.memory.heap.used",
        "mongot.jvm.memory.heap.max",
        "mongot.system.disk.space.data.path.percent.used",
    }
)
INDEX_METRICS = frozenset(name for name in METRICS if name.startswith(("mongot.health.", "mongot.index")))
TEXT_QUERY_METRICS = frozenset(
    {"mongot.query.total", "mongot.query.failed.total", "mongot.query.latency.max", "mongot.query.latency.avg"}
)
VECTOR_QUERY_METRICS = frozenset(
    {
        "mongot.query.vector_search.total",
        "mongot.query.vector_search.failed.total",
        "mongot.query.vector_search.latency.max",
        "mongot.query.vector_search.latency.avg",
    }
)

OPS_MANAGER_RESOURCE_ATTRIBUTES = frozenset(
    {
        HOST_ID,
        "k8s.namespace.name",
        "mongodb.opsmanager.os.type",
        "mongodb.opsmanager.service.name",
        "mongodb.opsmanager.service.port",
        "mongodb.opsmanager.service.type",
        "mongodb.opsmanager.service.version",
    }
)
# Scrapes always provide the hostname and memory size. Pod-based restart counts only
# provide the hostname when the collector can determine the pod's FQDN unambiguously.
MONGOT_RESOURCE_ATTRIBUTES = OPS_MANAGER_RESOURCE_ATTRIBUTES | {HOST_NAME, HOST_MEMORY_SIZE}
# Pipeline-internal attributes the forwarder must remove before exporting.
INTERNAL_RESOURCE_ATTRIBUTES = frozenset({"k8s.pod.name", "resolv.conf", "signal_to_metrics.service.instance.id"})


@dataclass(frozen=True)
class ForwarderTarget:
    """How the metrics forwarder of a single-cluster MongoDBSearch must identify its mongot hosts."""

    group_id: str
    namespace: str
    search_name: str
    mongot_version: str
    sharded: bool

    @classmethod
    def of(cls, mdbs: MongoDBSearch, group_id: str | None, sharded: bool) -> "ForwarderTarget":
        if not group_id:
            raise ValueError(f"No Ops Manager project ID for {mdbs.namespace}/{mdbs.name}")
        mdbs.reload()
        return cls(group_id, mdbs.namespace, mdbs.name, mdbs["status"]["version"], sharded)

    def host_id(self, hostname: str) -> str:
        pod_name = hostname.split(".", 1)[0]
        return hashlib.sha1(f"{self.group_id}-{self.namespace}-{pod_name}".encode()).hexdigest()

    def hostname_pattern(self) -> re.Pattern:
        prefix = re.escape(f"{self.search_name}-search-0-")
        domain = re.escape(f".{self.namespace}.svc.cluster.local")
        if self.sharded:
            return re.compile(rf"^{prefix}(?P<shard>.+)-\d+\.{prefix}(?P=shard)-svc{domain}$")
        return re.compile(rf"^{prefix}\d+\.{prefix}svc{domain}$")


class ExportLog:
    """The exports the tap recorded after a starting point, each decoded once."""

    def __init__(self, tap: MetricsTap, from_start: bool = False):
        health = tap.health()
        self.tap = tap
        self.instance = health["instance"]
        self.cursor = 0 if from_start else health["last_seq"]
        self.exports: list[RecordedExport] = []
        self.records: list[MetricRecord] = []

    def poll(self) -> "ExportLog":
        instance = self.tap.health()["instance"]
        if instance != self.instance:
            logger.warning(f"{TAP_NAME} restarted and lost the exports it recorded before")
            self.instance, self.cursor = instance, 0
        exports = self.tap.exports(after=self.cursor)
        if exports:
            if exports[0].seq != self.cursor + 1:
                logger.warning(
                    f"{TAP_NAME} evicted exports {self.cursor + 1}..{exports[0].seq - 1} before they were read"
                )
            self.cursor = exports[-1].seq
        for export in exports:
            self.exports.append(export)
            self.records.extend(export.metric_records())
        return self

    def names_by_host(self) -> dict[str, set[str]]:
        """The metrics each host exported values for, leaving out staleness markers."""
        names = defaultdict(set)
        for record in self.records:
            if record.values:
                names[record.host_id].add(record.name)
        return names

    def latest(self, name: str) -> dict[str, MetricRecord]:
        """The most recently exported values of a metric, per host id."""
        return {record.host_id: record for record in self.records if record.name == name and record.values}


def wait_for_metrics(
    log: ExportLog,
    target: ForwarderTarget,
    hostnames: set[str],
    names: frozenset[str],
    timeout: int = 600,
    on_tick: Optional[Callable[[], None]] = None,
    *,
    ambiguous_dns: bool = False,
):
    """Waits until every mongot host has exported all the named metrics, then checks
    everything in the log against the contract. on_tick runs before every poll."""
    expected = {target.host_id(hostname): hostname for hostname in hostnames}

    def reported() -> tuple[bool, str]:
        if on_tick is not None:
            on_tick()
        by_host = log.poll().names_by_host()
        missing = {hostname: sorted(names - by_host.get(host_id, set())) for host_id, hostname in expected.items()}
        missing = {hostname: names for hostname, names in missing.items() if names}
        return not missing, f"{len(log.exports)} exports, missing per host: {missing}"

    _wait(reported, timeout, "mongot hosts to export metrics through the metrics tap")
    log_catalog(log)
    assert_contract(log, target, restart_hostnames=None if ambiguous_dns else expected)


def wait_for_reported_hosts(tap: MetricsTap, target: ForwarderTarget, hostnames: set[str], timeout: int = 900):
    """Waits until the latest exports come from exactly the given mongot hosts, from both the
    scraped mongot metrics and the pod-based restart counts: new pods must start being reported
    and removed ones must stop."""
    log = ExportLog(tap)
    expected = {target.host_id(hostname): hostname for hostname in hostnames}
    window = HOST_WINDOW_SECONDS

    def describe(host_ids: set[str]) -> list[str]:
        return sorted(expected.get(host_id, f"unexpected host {host_id}") for host_id in host_ids)

    def converged() -> tuple[bool, str]:
        log.poll()
        if not log.exports or log.exports[-1].received_at - log.exports[0].received_at < window:
            return False, f"{len(log.exports)} exports so far, waiting for {window}s of exports"
        recent = [
            record
            for record in log.records
            if record.values and record.received_at >= log.exports[-1].received_at - window
        ]
        mongot = {record.host_id for record in recent if record.name != RESTARTS}
        restarts = {record.host_id for record in recent if record.name == RESTARTS}
        return (
            mongot == restarts == set(expected),
            f"mongot metrics from {describe(mongot)}, restarts from {describe(restarts)}",
        )

    _wait(converged, timeout, f"the exported mongot hosts to converge to {sorted(hostnames)}")
    wait_for_metrics(log, target, hostnames, IDLE_METRICS, timeout=timeout)


def wait_for_restart_count(
    tap: MetricsTap, target: ForwarderTarget, hostname: str, restart_count: int, timeout: int = 600
):
    log = ExportLog(tap)
    host_id = target.host_id(hostname)

    def reported() -> tuple[bool, str]:
        record = log.poll().latest(RESTARTS).get(host_id)
        value = record.values[-1] if record is not None and record.values else None
        return value is not None and value >= restart_count, f"{RESTARTS} of {hostname} is {value}"

    _wait(reported, timeout, f"{RESTARTS} of {hostname} to reach {restart_count}")
    assert_contract(log, target, restart_hostnames={host_id: hostname})


def wait_for_steady_indexes(
    log: ExportLog,
    target: ForwarderTarget,
    hostnames: set[str],
    index_types: frozenset[str] = frozenset({"search", "vector_search"}),
    timeout: int = 600,
):
    """Waits until every mongot host reports each of its indexes in exactly one status, STEADY,
    and has indexes of all index_types."""

    def host_problem(host_id: str) -> Optional[str]:
        status = log.latest("mongot.indexStats.status.code").get(host_id)
        lag = log.latest("mongot.indexStats.replication.lag.ms").get(host_id)
        if status is None or lag is None:
            return "no per-index metrics yet"
        statuses = defaultdict(dict)
        for point in status.data_points:
            statuses[point.attributes["indexId_logString"]][point.attributes["status"]] = point.value
        not_steady = {index: s for index, s in statuses.items() if s.get("STEADY") != 1 or sum(s.values()) != 1}
        if not_steady:
            return f"indexes not STEADY: {not_steady}"
        types = {point.attributes["indexType"] for point in lag.data_points}
        if not index_types <= types:
            return f"index types {sorted(types)}, expected {sorted(index_types)}"
        return None

    def steady() -> tuple[bool, str]:
        log.poll()
        problems = {hostname: host_problem(target.host_id(hostname)) for hostname in hostnames}
        problems = {hostname: problem for hostname, problem in problems.items() if problem}
        return not problems, str(problems)

    _wait(steady, timeout, "mongot hosts to export STEADY search indexes")


def wait_for_counter_totals(
    log: ExportLog, target: ForwarderTarget, hostnames: set[str], minimums: dict[str, int], timeout: int = 600
):
    """Waits until each counter, summed over the latest export of every mongot host, reaches its minimum."""
    assert all(minimum > 0 for minimum in minimums.values()), f"the workload issued no queries for some of {minimums}"
    host_ids = {target.host_id(hostname) for hostname in hostnames}

    def caught_up() -> tuple[bool, str]:
        log.poll()
        totals = {
            name: sum(sum(record.values) for host_id, record in log.latest(name).items() if host_id in host_ids)
            for name in minimums
        }
        return (
            all(totals[name] >= minimum for name, minimum in minimums.items()),
            f"totals {totals}, minimums {minimums}",
        )

    _wait(caught_up, timeout, "mongot query counters to count the workload")


def assert_exports_stop(tap: MetricsTap, namespace: str, deployment_name: str):
    """Once the forwarder pods are gone, nothing may export anymore."""
    core = client.CoreV1Api()

    def pods_gone() -> tuple[bool, str]:
        pods = core.list_namespaced_pod(namespace, label_selector=f"app={deployment_name}").items
        return not pods, f"{len(pods)} pods left"

    _wait(pods_gone, 300, f"{deployment_name} pods to terminate")
    last_seq = tap.last_seq()
    time.sleep(EXPORT_PERIOD_SECONDS)
    assert tap.last_seq() == last_seq, f"{tap.last_seq() - last_seq} exports arrived after {deployment_name} was gone"


def assert_only_exports_proxied(tap: MetricsTap):
    """Only the OTLP exporter may use the proxy: the scrapes and the Kubernetes API calls go direct."""
    calls = tap.calls()
    assert not calls, f"{TAP_NAME} proxied requests other than OTLP metric exports: {calls}"


def assert_contract(log: ExportLog, target: ForwarderTarget, *, restart_hostnames: dict[str, str] | None):
    """restart_hostnames maps known host IDs to pod FQDNs; None means the resolver is ambiguous."""
    problems: set[str] = set()
    if not log.exports:
        problems.add("no exports were recorded")
    elif not any(200 <= export.upstream_status < 300 for export in log.exports):
        problems.add("Ops Manager accepted none of the exports")
    for export in log.exports:
        problems.update(_transport_problems(export, target))
    for record in log.records:
        problems.update(_metric_problems(record))
    for resource, names, has_values in _resources(log.records):
        problems.update(_resource_problems(resource, names, has_values, target))
        if RESTARTS not in names:
            continue
        host_id = resource.get(HOST_ID)
        if restart_hostnames is None:
            if HOST_NAME in resource:
                problems.add(f"{RESTARTS} for {host_id} exported {HOST_NAME} despite ambiguous DNS")
        elif HOST_NAME not in resource:
            problems.add(f"{RESTARTS} for {host_id} lacks {HOST_NAME}")
        elif host_id in restart_hostnames and resource[HOST_NAME] != restart_hostnames[host_id]:
            problems.add(
                f"{RESTARTS} for {host_id}: {HOST_NAME}={resource[HOST_NAME]!r}, expected {restart_hostnames[host_id]!r}"
            )
    assert not problems, f"{len(problems)} contract violations in {len(log.exports)} exports:\n" + "\n".join(
        sorted(problems)
    )


def _transport_problems(export: RecordedExport, target: ForwarderTarget) -> list[str]:
    problems = []
    expected_path = f"/agents/api/otlp/{target.group_id}/v1/metrics"
    if export.path != expected_path:
        problems.append(f"exported to {export.path}, expected {expected_path}")
    if export.auth_username != target.group_id:
        problems.append(f"Basic auth user {export.auth_username!r}, expected the project id {target.group_id}")
    if export.content_type != "application/x-protobuf":
        problems.append(f"Content-Type {export.content_type!r}, expected application/x-protobuf")
    if export.content_encoding != "gzip":
        problems.append(f"Content-Encoding {export.content_encoding!r}, expected gzip")
    # 5xx and unreachable upstreams are retried by the collector, a 4xx is a rejected export.
    if 400 <= export.upstream_status < 500:
        problems.append(f"Ops Manager answered {export.upstream_status}: {export.upstream_response_snippet}")
    return problems


def _metric_problems(record: MetricRecord) -> list[str]:
    shape = METRICS.get(record.name)
    if shape is None:
        return [f"{record.name} ({record.kind}) is not a metric Ops Manager knows"]
    problems = []
    actual = MetricShape(record.kind, record.monotonic, record.temporality if shape.temporality else None)
    if (actual.kind, actual.monotonic, actual.temporality) != (shape.kind, shape.monotonic, shape.temporality):
        problems.append(f"{record.name} is a {actual.describe()}, expected a {shape.describe()}")
    if not record.data_points:
        problems.append(f"{record.name} has no data points")
    for point in record.data_points:
        keys = frozenset(point.attributes)
        if (not shape.point_attributes <= keys) if shape.per_index else keys != shape.point_attributes:
            expected = f"{'at least ' if shape.per_index else ''}{sorted(shape.point_attributes)}"
            problems.append(f"{record.name} has data point attributes {sorted(keys)}, expected {expected}")
        if point.value is None and not point.no_recorded_value:
            problems.append(f"{record.name} has a data point without a value that is not a staleness marker")
    return problems


def _resources(records: list[MetricRecord]) -> list[tuple[dict, set[str], bool]]:
    """Every distinct resource with the metrics exported for it and whether any of them had values."""
    resources: dict[tuple, tuple[dict, set[str], list[bool]]] = {}
    for record in records:
        key = tuple(sorted((k, repr(v)) for k, v in record.resource.items()))
        resource, names, has_values = resources.setdefault(key, (record.resource, set(), [False]))
        names.add(record.name)
        has_values[0] = has_values[0] or bool(record.values)
    return [(resource, names, has_values[0]) for resource, names, has_values in resources.values()]


def _resource_problems(resource: dict, names: set[str], has_values: bool, target: ForwarderTarget) -> list[str]:
    problems = []
    is_restarts = RESTARTS in names
    if is_restarts and names != {RESTARTS}:
        problems.append(f"{RESTARTS} shares a resource with {sorted(names - {RESTARTS})}")
    kind = "restarts" if is_restarts else "mongot"
    missing = (OPS_MANAGER_RESOURCE_ATTRIBUTES if is_restarts else MONGOT_RESOURCE_ATTRIBUTES) - resource.keys()
    if missing:
        problems.append(f"{kind} resource lacks {sorted(missing)}")
    if leaked := INTERNAL_RESOURCE_ATTRIBUTES & resource.keys():
        problems.append(f"{kind} resource leaks {sorted(leaked)}")

    expected_values = {
        "k8s.namespace.name": target.namespace,
        "mongodb.opsmanager.os.type": "linux",
        "mongodb.opsmanager.service.type": "mongot",
        "mongodb.opsmanager.service.name": target.search_name,
        "mongodb.opsmanager.service.port": MONGOT_GRPC_PORT,
        "mongodb.opsmanager.service.version": target.mongot_version,
    }
    for key, value in expected_values.items():
        if key in resource and resource[key] != value:
            problems.append(f"{kind} resource {key}={resource[key]!r}, expected {value!r}")

    hostname = resource.get(HOST_NAME)
    if HOST_NAME in resource:
        if not isinstance(hostname, str) or (match := target.hostname_pattern().fullmatch(hostname)) is None:
            problems.append(f"{HOST_NAME} {hostname!r} is not the FQDN of a mongot pod of {target.search_name}")
        else:
            if resource.get(HOST_ID) != target.host_id(hostname):
                problems.append(f"{HOST_ID} of {hostname} is not sha1(<project id>-<namespace>-<pod name>)")
            if target.sharded and resource.get(SHARD_NAME) != match.group("shard"):
                problems.append(f"{SHARD_NAME} of {hostname} is {resource.get(SHARD_NAME)!r}")
    memory_size = resource.get(HOST_MEMORY_SIZE)
    # The size is read from a mongot metric, so it is 0 in the export of a disappearing mongot's
    # staleness markers.
    if memory_size is not None and has_values and (not isinstance(memory_size, int) or memory_size <= 0):
        problems.append(f"{HOST_MEMORY_SIZE} is {memory_size!r}, expected a positive int")
    if target.sharded and not resource.get(SHARD_NAME):
        problems.append(f"{kind} resource of a sharded source lacks {SHARD_NAME}")
    if not target.sharded and SHARD_NAME in resource:
        problems.append(f"{kind} resource of a replica set source has {SHARD_NAME}")
    return problems


def log_catalog(log: ExportLog):
    """Logs every exported metric's shape and attribute keys, to refine the pins from CI runs."""
    catalog: dict[str, dict] = {}
    for record in log.records:
        entry = catalog.setdefault(
            record.name,
            {
                "shape": f"{record.kind} monotonic={record.monotonic} temporality={record.temporality}",
                "keys": set(),
                "hosts": set(),
            },
        )
        entry["keys"].update(key for point in record.data_points for key in point.attributes)
        entry["hosts"].add(record.host_id)
    lines = [
        f"  {name:<52} {entry['shape']:<50} hosts={len(entry['hosts'])} point attributes={sorted(entry['keys'])}"
        for name, entry in sorted(catalog.items())
    ]
    for resource, names, _ in _resources(log.records):
        lines.append(f"  {'restarts' if RESTARTS in names else 'mongot'} resource attributes: {sorted(resource)}")
    logger.info(f"metrics forwarder exported {len(log.exports)} times:\n" + "\n".join(dict.fromkeys(lines)))


def _wait(condition: Callable[[], tuple[bool, str]], timeout: int, msg: str):
    last = ""

    def check() -> tuple[bool, str]:
        nonlocal last
        done, last = condition()
        return done, last

    try:
        run_periodically(
            check, timeout=timeout, sleep_time=POLL_SECONDS, msg=msg, name=getattr(condition, "__name__", msg)
        )
    except AssertionError as e:
        raise AssertionError(f"{e} waiting for {msg}: {last}") from None
