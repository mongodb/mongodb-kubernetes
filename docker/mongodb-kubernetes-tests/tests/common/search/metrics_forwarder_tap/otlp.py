"""Decodes the OTLP metric exports recorded by the metrics forwarder tap into flat, assertion-friendly records."""

import base64
import gzip
from collections.abc import Iterable
from dataclasses import dataclass, field
from typing import Any

from google.protobuf import json_format
from opentelemetry.proto.collector.metrics.v1.metrics_service_pb2 import ExportMetricsServiceRequest
from opentelemetry.proto.common.v1.common_pb2 import AnyValue, KeyValue
from opentelemetry.proto.metrics.v1.metrics_pb2 import AggregationTemporality, DataPointFlags

GAUGE = "gauge"
SUM = "sum"
HISTOGRAM = "histogram"
EXPONENTIAL_HISTOGRAM = "exponential_histogram"
SUMMARY = "summary"


@dataclass(frozen=True)
class DataPoint:
    attributes: dict[str, Any]
    value: float | int | None
    time_unix_nano: int
    start_time_unix_nano: int
    flags: int = 0

    @property
    def no_recorded_value(self) -> bool:
        """A staleness marker: the Prometheus receiver sends one for every series that disappears."""
        return bool(self.flags & DataPointFlags.DATA_POINT_FLAGS_NO_RECORDED_VALUE_MASK)


@dataclass(frozen=True)
class MetricRecord:
    """One metric of one resource in one export."""

    export_seq: int
    received_at: float
    resource: dict[str, Any]
    scope_name: str
    name: str
    kind: str | None
    unit: str
    monotonic: bool | None
    temporality: str | None
    data_points: list[DataPoint] = field(default_factory=list)

    @property
    def host_id(self) -> str:
        host_id = self.resource.get("mongodb.opsmanager.host.id")
        if not isinstance(host_id, str) or not host_id:
            raise AssertionError(
                f"export {self.export_seq}: {self.name} has invalid mongodb.opsmanager.host.id={host_id!r}"
            )
        return host_id

    @property
    def values(self) -> list[float | int]:
        return [dp.value for dp in self.data_points if dp.value is not None and not dp.no_recorded_value]


@dataclass(frozen=True)
class RecordedExport:
    """One OTLP export request the collector sent through the tap, plus Ops Manager's answer to it."""

    seq: int
    received_at: float
    path: str
    group_id: str
    auth_username: str | None
    content_type: str | None
    content_encoding: str | None
    body_size: int
    upstream_status: int
    upstream_error: str | None
    upstream_response_snippet: str
    body: bytes

    @classmethod
    def from_tap(cls, raw: dict) -> "RecordedExport":
        return cls(
            seq=raw["seq"],
            received_at=raw["received_at"],
            path=raw["path"],
            group_id=raw["group_id"],
            auth_username=raw.get("auth_username"),
            content_type=raw.get("content_type"),
            content_encoding=raw.get("content_encoding"),
            body_size=raw["body_size"],
            upstream_status=raw["upstream_status"],
            upstream_error=raw.get("upstream_error"),
            upstream_response_snippet=raw.get("upstream_response_snippet", ""),
            body=base64.b64decode(raw["body_b64"]),
        )

    def decode(self) -> ExportMetricsServiceRequest:
        body = self.body
        encoding = (self.content_encoding or "").lower()
        if encoding == "gzip":
            body = gzip.decompress(body)
        elif encoding not in ("", "identity"):
            raise ValueError(f"export {self.seq}: unsupported Content-Encoding {self.content_encoding!r}")

        request = ExportMetricsServiceRequest()
        if (self.content_type or "").lower().startswith("application/json"):
            json_format.Parse(body, request)
        else:
            request.ParseFromString(body)
        return request

    def metric_records(self) -> list[MetricRecord]:
        records = []
        for resource_metrics in self.decode().resource_metrics:
            resource = attributes_to_dict(resource_metrics.resource.attributes)
            for scope_metrics in resource_metrics.scope_metrics:
                for metric in scope_metrics.metrics:
                    records.append(
                        MetricRecord(
                            export_seq=self.seq,
                            received_at=self.received_at,
                            resource=resource,
                            scope_name=scope_metrics.scope.name,
                            name=metric.name,
                            unit=metric.unit,
                            **_metric_shape(metric),
                        )
                    )
        return records


def _metric_shape(metric) -> dict:
    kind = metric.WhichOneof("data")
    if kind == GAUGE:
        return dict(kind=GAUGE, monotonic=None, temporality=None, data_points=_number_points(metric.gauge.data_points))
    if kind == SUM:
        return dict(
            kind=SUM,
            monotonic=metric.sum.is_monotonic,
            temporality=_temporality(metric.sum.aggregation_temporality),
            data_points=_number_points(metric.sum.data_points),
        )
    if kind == HISTOGRAM:
        points = [_point(p, p.sum if p.HasField("sum") else None) for p in metric.histogram.data_points]
        return dict(
            kind=HISTOGRAM,
            monotonic=None,
            temporality=_temporality(metric.histogram.aggregation_temporality),
            data_points=points,
        )
    if kind == EXPONENTIAL_HISTOGRAM:
        points = [_point(p, p.sum if p.HasField("sum") else None) for p in metric.exponential_histogram.data_points]
        return dict(
            kind=EXPONENTIAL_HISTOGRAM,
            monotonic=None,
            temporality=_temporality(metric.exponential_histogram.aggregation_temporality),
            data_points=points,
        )
    if kind == SUMMARY:
        points = [_point(p, p.sum) for p in metric.summary.data_points]
        return dict(kind=SUMMARY, monotonic=None, temporality=None, data_points=points)
    return dict(kind=None, monotonic=None, temporality=None, data_points=[])


def _number_points(points) -> list[DataPoint]:
    result = []
    for p in points:
        which = p.WhichOneof("value")
        result.append(_point(p, getattr(p, which) if which else None))
    return result


def _point(p, value) -> DataPoint:
    return DataPoint(
        attributes=attributes_to_dict(p.attributes),
        value=value,
        time_unix_nano=p.time_unix_nano,
        start_time_unix_nano=p.start_time_unix_nano,
        flags=p.flags,
    )


def _temporality(value: int) -> str:
    return AggregationTemporality.Name(value).removeprefix("AGGREGATION_TEMPORALITY_").lower()


def attributes_to_dict(attributes: Iterable[KeyValue]) -> dict[str, Any]:
    return {kv.key: any_value(kv.value) for kv in attributes}


def any_value(value: AnyValue) -> Any:
    which = value.WhichOneof("value")
    if which is None:
        return None
    if which == "array_value":
        return [any_value(v) for v in value.array_value.values]
    if which == "kvlist_value":
        return attributes_to_dict(value.kvlist_value.values)
    return getattr(value, which)
