#!/usr/bin/env python3
# Copyright (c) NVIDIA CORPORATION.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Render the pinned exporter chart and update the embedded port/probe data."""

import argparse
import hashlib
import json
import subprocess
import sys
import tempfile
from pathlib import Path

try:
    import yaml
except ImportError as exc:
    raise SystemExit("PyYAML is required. Install it with: pip install pyyaml") from exc


CHART_NAME = "dcgm-exporter"
CHART_VERSION = "4.10.0"
CHART_SHA256 = "2717f86f35b18d65df8c6363c89ef14aa9beb026314855c0164f211f3ff6bc52"
CHART_REPOSITORY = "https://nvidia.github.io/dcgm-exporter/helm-charts"
DEFAULT_OUTPUT = Path("internal/dcgmexporter/deployment_defaults.json")
METRICS_PORT_NAME = "metrics"
HEALTH_PORT_NAME = "health"
PROBE_TIMING_FIELDS = {
    "initialDelaySeconds",
    "timeoutSeconds",
    "periodSeconds",
    "successThreshold",
    "failureThreshold",
}


def run(command):
    """Run Helm and include its error output if the command fails."""
    try:
        result = subprocess.run(command, check=True, text=True, capture_output=True)
    except subprocess.CalledProcessError as exc:
        details = exc.stderr.strip()
        raise RuntimeError(f"command failed: {' '.join(command)}\n{details}") from exc
    return result.stdout


def find_one(objects, kind, description):
    """Find the chart object that supplies the settings to copy."""
    matches = [
        item
        for item in objects
        if item
        and item.get("kind") == kind
        and item.get("metadata", {}).get("labels", {}).get("app.kubernetes.io/name")
        == CHART_NAME
    ]
    if len(matches) != 1:
        raise ValueError(f"expected one chart {description}, found {len(matches)}")
    return matches[0]


def named_port(ports, name):
    """Read a container port the Operator can use without binding a host port."""
    matches = [port for port in ports if port.get("name") == name]
    if len(matches) != 1:
        raise ValueError(f"expected one container port named {name!r}, found {len(matches)}")

    port = matches[0]
    number = port.get("containerPort")
    if type(number) is not int or not 1 <= number <= 65535:
        raise ValueError(f"container port {name!r} must be a valid TCP port")
    if set(port) - {"name", "containerPort", "protocol"}:
        raise ValueError(f"container port {name!r} must specify only name, containerPort and protocol")
    if port.get("protocol", "TCP") != "TCP":
        raise ValueError(f"container port {name!r} must use TCP")
    return number


def listen_port(address, description):
    """Read the TCP port from an exporter listener address."""
    try:
        port = int(address.rsplit(":", 1)[1])
    except (AttributeError, IndexError, ValueError) as exc:
        raise ValueError(f"{description} must have a numeric TCP port") from exc
    if not 1 <= port <= 65535:
        raise ValueError(f"{description} must use a TCP port from 1 to 65535")
    return port


def validate_service(service, metrics_port):
    """Check that the chart Service sends scrapes to the metrics port."""
    ports = service.get("spec", {}).get("ports", [])
    matches = [port for port in ports if port.get("name") == METRICS_PORT_NAME]
    if len(matches) != 1:
        raise ValueError("expected one chart Service port named metrics")

    port = matches[0]
    if port.get("port") != metrics_port:
        raise ValueError("chart Service and container metrics ports do not match")
    target_port = port.get("targetPort", port.get("port"))
    if target_port not in (metrics_port, METRICS_PORT_NAME):
        raise ValueError("chart Service targetPort does not match the container metrics port")


def validate_probe(probe, name, path):
    """Check that a kubelet probe uses the expected path and health port."""
    handler = probe.get("httpGet") if isinstance(probe, dict) else None
    if (
        not handler
        or handler.get("port") != HEALTH_PORT_NAME
        or handler.get("scheme", "HTTP") != "HTTP"
        or handler.get("path") != path
    ):
        raise ValueError(f"chart {name} must use HTTP GET {path} on the named health port")
    if set(handler) - {"path", "port", "scheme"} or set(probe) - PROBE_TIMING_FIELDS - {"httpGet"}:
        raise ValueError(f"chart {name} may only set its HTTP path, port, scheme and timing")
    for field in PROBE_TIMING_FIELDS.intersection(probe):
        minimum = 0 if field == "initialDelaySeconds" else 1
        if type(probe[field]) is not int or not minimum <= probe[field] <= 2**31 - 1:
            raise ValueError(f"chart {name}.{field} must be an integer from {minimum} to {2**31 - 1}")


def extract_deployment_defaults(manifests, chart_version):
    """Validate the rendered chart and extract the exporter ports and probes."""
    objects = list(yaml.safe_load_all(manifests))
    daemonset = find_one(objects, "DaemonSet", "DaemonSet")
    service = find_one(objects, "Service", "metrics Service")
    config_maps = [
        item
        for item in objects
        if item
        and item.get("kind") == "ConfigMap"
        and item.get("metadata", {}).get("labels", {}).get("app.kubernetes.io/name")
        == CHART_NAME
        and "config.yaml" in item.get("data", {})
    ]
    if len(config_maps) != 1:
        raise ValueError(f"expected one chart config ConfigMap with config.yaml, found {len(config_maps)}")
    config_map = config_maps[0]

    containers = daemonset.get("spec", {}).get("template", {}).get("spec", {}).get("containers", [])
    matches = []
    for container in containers:
        ports = container.get("ports", [])
        if any(port.get("name") == METRICS_PORT_NAME for port in ports) and any(
            port.get("name") == HEALTH_PORT_NAME for port in ports
        ):
            matches.append(container)
    if len(matches) != 1:
        raise ValueError(f"expected one exporter container with metrics and health ports, found {len(matches)}")

    container = matches[0]
    ports = container.get("ports", [])
    if len(ports) != 2:
        raise ValueError("chart exporter must declare only the metrics and health ports")
    metrics_port = named_port(ports, METRICS_PORT_NAME)
    health_port = named_port(ports, HEALTH_PORT_NAME)
    if metrics_port == health_port:
        raise ValueError("metrics and health ports must be distinct")

    # The file, Service, and container must agree on their ports.
    config = yaml.safe_load(config_map["data"]["config.yaml"])
    metrics_address = config.get("outputs", {}).get("prometheus", {}).get("listen", "")
    health_address = config.get("server", {}).get("listen_health", "")
    if listen_port(metrics_address, "config.outputs.prometheus.listen") != metrics_port:
        raise ValueError("chart config and container metrics ports do not match")
    if listen_port(health_address, "config.server.listen_health") != health_port:
        raise ValueError("chart config and container health ports do not match")
    validate_service(service, metrics_port)

    for name, path in (("startupProbe", "/healthz"), ("livenessProbe", "/healthz"), ("readinessProbe", "/readyz")):
        validate_probe(container.get(name), name, path)

    normalized_ports = []
    for port in ports:
        normalized = dict(port)
        normalized.setdefault("protocol", "TCP")
        normalized_ports.append(normalized)

    return {
        "_generatedBy": "make update-dcgm-exporter-deployment-defaults",
        "chartVersion": chart_version,
        "ports": normalized_ports,
        "startupProbe": container["startupProbe"],
        "livenessProbe": container["livenessProbe"],
        "readinessProbe": container["readinessProbe"],
    }


def get_chart(helm, chart_path, version, archive_sha256, temporary_directory):
    """Open a local chart or fetch the pinned release and check its identity."""
    if chart_path:
        chart = Path(chart_path)
    else:
        run(
            [
                helm,
                "pull",
                "--repo",
                CHART_REPOSITORY,
                CHART_NAME,
                "--version",
                version,
                "--destination",
                str(temporary_directory),
            ]
        )
        chart = temporary_directory / f"{CHART_NAME}-{version}.tgz"
        if hashlib.sha256(chart.read_bytes()).hexdigest() != archive_sha256.lower():
            raise ValueError(f"downloaded {CHART_NAME} {version} chart does not match the expected SHA-256")

    metadata = yaml.safe_load(run([helm, "show", "chart", str(chart)]))
    if metadata.get("name") != CHART_NAME:
        raise ValueError(f"chart name is {metadata.get('name')!r}, expected {CHART_NAME!r}")
    if metadata.get("version") != version:
        raise ValueError(f"chart version is {metadata.get('version')!r}, expected pinned version {version!r}")
    return chart


def main():
    """Render the exporter chart and save its validated deployment defaults."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--chart", help="local chart directory or archive; defaults to the pinned public chart")
    parser.add_argument("--chart-version", default=CHART_VERSION, help="required DCGM Exporter chart version")
    parser.add_argument("--chart-sha256", default=CHART_SHA256, help="expected SHA-256 of the downloaded chart")
    parser.add_argument("--helm", default="helm", help="Helm executable")
    parser.add_argument("--output", type=Path, default=DEFAULT_OUTPUT, help="generated defaults JSON path")
    args = parser.parse_args()

    try:
        with tempfile.TemporaryDirectory(prefix="dcgm-exporter-chart-") as temporary_directory:
            chart = get_chart(
                args.helm, args.chart, args.chart_version, args.chart_sha256, Path(temporary_directory)
            )
            rendered = run(
                [
                    args.helm,
                    "template",
                    "gpu-operator",
                    str(chart),
                    "--namespace",
                    "gpu-operator",
                    "--kube-version",
                    "1.31.0",
                ]
            )
            defaults = extract_deployment_defaults(rendered, args.chart_version)

        args.output.parent.mkdir(parents=True, exist_ok=True)
        args.output.write_text(json.dumps(defaults, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    except (AttributeError, KeyError, OSError, RuntimeError, TypeError, ValueError) as exc:
        print(exc, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
