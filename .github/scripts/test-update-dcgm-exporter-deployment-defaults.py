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
import runpy
import unittest
from pathlib import Path

import yaml


EXTRACT_DEFAULTS = runpy.run_path(
    Path(__file__).with_name("update-dcgm-exporter-deployment-defaults.py")
)["extract_deployment_defaults"]


class DeploymentDefaultsTest(unittest.TestCase):
    def setUp(self):
        """Build the three chart objects that must agree on the exporter listeners."""
        metadata = {"labels": {"app.kubernetes.io/name": "dcgm-exporter"}}
        self.config = {
            "outputs": {"prometheus": {"listen": ":9400"}},
            "server": {"listen_health": ":9401"},
        }
        self.service_port = {"name": "metrics", "port": 9400, "targetPort": "metrics"}
        self.container = {
            "ports": [
                {"name": "metrics", "containerPort": 9400},
                {"name": "health", "containerPort": 9401},
            ],
            "startupProbe": {"httpGet": {"path": "/healthz", "port": "health"}},
            "livenessProbe": {"httpGet": {"path": "/healthz", "port": "health"}},
            "readinessProbe": {"httpGet": {"path": "/readyz", "port": "health"}},
        }
        self.objects = [
            {
                "kind": "DaemonSet",
                "metadata": metadata,
                "spec": {"template": {"spec": {"containers": [self.container]}}},
            },
            {"kind": "Service", "metadata": metadata, "spec": {"ports": [self.service_port]}},
            {"kind": "ConfigMap", "metadata": metadata},
        ]

    def extract(self):
        """Serialize the current fixture the same way Helm emits its manifests."""
        self.objects[2]["data"] = {"config.yaml": yaml.safe_dump(self.config)}
        return EXTRACT_DEFAULTS(yaml.safe_dump_all(self.objects), "4.10.0")

    def test_extracts_compatible_ports_and_probes(self):
        """A valid chart supplies named TCP ports and HTTP paths to the Operator."""
        defaults = self.extract()
        self.assertEqual(defaults["ports"], [
            {"name": "metrics", "containerPort": 9400, "protocol": "TCP"},
            {"name": "health", "containerPort": 9401, "protocol": "TCP"},
        ])
        self.assertEqual(defaults["readinessProbe"]["httpGet"]["path"], "/readyz")

    def test_rejects_incompatible_or_unexpected_fields(self):
        """Fail the update when the chart changes the listener contract or adds unrelated settings."""
        cases = [
            (
                "wrong health listener", self.config["server"], "listen_health",
                ":9501", "config and container health ports",
            ),
            (
                "wrong Service target", self.service_port, "targetPort",
                "health", "Service targetPort",
            ),
            (
                "wrong probe path", self.container["readinessProbe"]["httpGet"], "path",
                "/metrics", "chart readinessProbe",
            ),
            (
                "extra port", self.container, "ports",
                self.container["ports"] + [{"name": "other", "containerPort": 9402}], "only the metrics and health ports",
            ),
            (
                "host port", self.container["ports"][0], "hostPort",
                9400, "only name, containerPort and protocol",
            ),
            (
                "probe headers", self.container["startupProbe"]["httpGet"], "httpHeaders",
                [], "may only set its HTTP path",
            ),
        ]
        for description, mapping, key, value, error in cases:
            with self.subTest(description):
                previous = mapping.get(key)
                mapping[key] = value
                try:
                    with self.assertRaisesRegex(ValueError, error):
                        self.extract()
                finally:
                    if previous is None:
                        del mapping[key]
                    else:
                        mapping[key] = previous


if __name__ == "__main__":
    unittest.main()
