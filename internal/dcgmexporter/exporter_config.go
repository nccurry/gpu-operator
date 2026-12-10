/**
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
**/

package dcgmexporter

import (
	"bytes"
	"encoding/json"
	"fmt"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// The exporterConfig field holds the user's exporter YAML. The Operator merges it over
// the config it generates and leaves everything else for the exporter to validate.

const (
	exporterConfigField = "spec.dcgmExporter.exporterConfig"
	webConfigField      = "spec.dcgmExporter.webConfig"
)

// CheckLegacyImageConfig returns an error if spec sets exporterConfig or webConfig. Call
// it for exporters before 4.10, which take their settings from env vars and can't read
// the YAML.
func CheckLegacyImageConfig(spec *gpuv1.DCGMExporterSpec) error {
	// Before 4.10 the probes use the metrics port over plain HTTP, so HTTPS would fail them.
	if spec.WebConfig != nil {
		return fmt.Errorf("%s needs DCGM Exporter 4.10 or later; remove it or use a newer exporter image", webConfigField)
	}
	exporterConfig, err := parseExporterConfig(spec)
	if err != nil || len(exporterConfig) == 0 {
		return err
	}
	return fmt.Errorf("%s needs DCGM Exporter 4.10 or later; remove it or use a newer exporter image", exporterConfigField)
}

// ExporterConfigEnablesPodMetadata reports whether exporterConfig turns on pod UID or pod
// label enrichment, which needs read access to Pods.
func ExporterConfigEnablesPodMetadata(spec *gpuv1.DCGMExporterSpec) bool {
	// RenderConfig reports a parse error.
	exporterConfig, _ := parseExporterConfig(spec)
	podUID, _ := lookup(exporterConfig, "sources", "kubernetes", "pod_uid").(bool)
	podLabels, _ := lookup(exporterConfig, "sources", "kubernetes", "pod_labels", "enabled").(bool)
	return podUID || podLabels
}

// parseExporterConfig returns nil when exporterConfig is not set.
func parseExporterConfig(spec *gpuv1.DCGMExporterSpec) (map[string]any, error) {
	if spec.ExporterConfig == nil || len(spec.ExporterConfig.Raw) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(spec.ExporterConfig.Raw))
	// Keep numbers as written instead of turning them into floats.
	decoder.UseNumber()
	var exporterConfig map[string]any
	if err := decoder.Decode(&exporterConfig); err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", exporterConfigField, err)
	}
	return exporterConfig, nil
}

// mergeConfig merges overlay into config. Maps merge by key, and lists and other values
// replace the value in config.
func mergeConfig(config, overlay map[string]any) {
	for key, value := range overlay {
		switch value := value.(type) {
		case nil:
			// Helm upgrades and kubectl apply send null to delete a key, so an overlay
			// rarely keeps one. Treat it as no change rather than writing null.
		case map[string]any:
			target, ok := config[key].(map[string]any)
			if !ok {
				// Build the map through mergeConfig so nested nulls are left out too.
				target = map[string]any{}
				config[key] = target
			}
			mergeConfig(target, value)
		default:
			config[key] = value
		}
	}
}

// lookup returns the value at path, or nil if it is missing.
func lookup(config map[string]any, path ...string) any {
	var value any = config
	for _, key := range path {
		parent, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = parent[key]
	}
	return value
}
