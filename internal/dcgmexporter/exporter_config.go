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
	"errors"
	"fmt"
	"strings"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// The exporterConfig field holds the user's exporter YAML. The Operator merges it over
// the config it generates and leaves everything else for the exporter to validate.

const exporterConfigField = "spec.dcgmExporter.exporterConfig"

// CheckLegacyImageConfig returns an error if spec sets exporterConfig. Call it for
// exporters before 4.10, which take their settings from env vars and can't read the YAML.
func CheckLegacyImageConfig(spec *gpuv1.DCGMExporterSpec) error {
	exporterConfig, err := parseExporterConfig(spec)
	if err != nil || len(exporterConfig) == 0 {
		return err
	}
	return fmt.Errorf("%s needs DCGM Exporter 4.10 or later; remove it or use a newer exporter image", exporterConfigField)
}

// HostEngineIsLoopback reports whether exporterConfig points the exporter at a DCGM host
// engine on the node's loopback address, which it can reach only on the node network.
func HostEngineIsLoopback(spec *gpuv1.DCGMExporterSpec) bool {
	// RenderConfig reports a parse error.
	exporterConfig, _ := parseExporterConfig(spec)
	hostEngine, _ := lookup(exporterConfig, "sources", "dcgm", "hostengine").(string)
	return strings.HasPrefix(hostEngine, "localhost") || strings.HasPrefix(hostEngine, "127.0.0.1")
}

// ExporterConfigEnablesPodMetadata reports whether exporterConfig turns on pod UID or pod
// label enrichment, which needs read access to Pods.
func ExporterConfigEnablesPodMetadata(spec *gpuv1.DCGMExporterSpec) bool {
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
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", exporterConfigField, err)
	}
	if value == nil {
		return nil, nil
	}
	exporterConfig, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New(exporterConfigField + " must be a YAML mapping")
	}
	return exporterConfig, nil
}

// mergeConfig merges overlay into config. Maps merge by key; lists and other values
// replace the generated value, and null removes it.
func mergeConfig(config, overlay map[string]any) {
	for key, value := range overlay {
		overlayMap, overlayIsMap := value.(map[string]any)
		configMap, configIsMap := config[key].(map[string]any)
		switch {
		case value == nil:
			delete(config, key)
		case overlayIsMap && configIsMap:
			mergeConfig(configMap, overlayMap)
		default:
			config[key] = value
		}
	}
}

// setValue sets the value at path, replacing anything on the way that is not a map.
func setValue(config map[string]any, value any, path ...string) {
	for _, key := range path[:len(path)-1] {
		next, ok := config[key].(map[string]any)
		if !ok {
			next = map[string]any{}
			config[key] = next
		}
		config = next
	}
	config[path[len(path)-1]] = value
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
