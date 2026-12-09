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
	"io"
	"strings"

	yamlv3 "go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/util/validation"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const (
	configField      = "dcgmExporter.config"
	metricsConfigKey = "dcgm-metrics.csv"
	maxConfigDepth   = 64
	maxConfigWork    = 1 << 20
)

// configInput holds inline exporter settings and the legacy CSV name.
type configInput struct {
	overlay map[string]any
	csvName *string
}

// splitConfig separates inline exporter options from the legacy CSV keys.
func splitConfig(spec *gpuv1.DCGMExporterSpec) (configInput, error) {
	if spec.Config == nil {
		return configInput{}, nil
	}

	if err := checkConfigInput(spec.Config.Raw); err != nil {
		return configInput{}, fmt.Errorf("%s %w", configField, err)
	}

	overlay, err := decodeConfigObject(spec.Config.Raw)
	if err != nil {
		return configInput{}, fmt.Errorf("%s must be a YAML mapping", configField)
	}

	input := configInput{overlay: overlay}
	if csvName, exists := overlay["name"]; exists {
		name, ok := csvName.(string)
		if !ok || name != "" && len(validation.IsDNS1123Subdomain(name)) != 0 {
			return configInput{}, fmt.Errorf("%s.name must be a valid ConfigMap name", configField)
		}
		input.csvName = &name
	}

	if _, exists := overlay["configMap"]; exists {
		return configInput{}, fmt.Errorf(
			"%s.configMap is unsupported. Put exporter YAML directly under %s",
			configField, configField,
		)
	}

	delete(overlay, "name")
	delete(overlay, "create")
	delete(overlay, "data")
	return input, nil
}

// checkConfigInput bounds YAML expansion before converting aliases or rendering indentation.
func checkConfigInput(raw []byte) error {
	var document yamlv3.Node
	decoder := yamlv3.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&document); err != nil || len(document.Content) != 1 || document.Content[0].Kind != yamlv3.MappingNode {
		return errors.New("must contain a YAML mapping")
	}
	if err := decoder.Decode(new(yamlv3.Node)); !errors.Is(err, io.EOF) {
		return errors.New("must contain a single YAML mapping")
	}

	budget := maxConfigWork
	if !fitsConfigBudget(document.Content[0], 0, &budget) {
		return errors.New("is too large or deeply nested to render")
	}
	return nil
}

// fitsConfigBudget charges for each expanded node and its approximate indentation.
func fitsConfigBudget(node *yamlv3.Node, depth int, budget *int) bool {
	*budget -= len(node.Value) + 2*depth + 1
	if *budget < 0 || depth > maxConfigDepth {
		return false
	}
	if node.Kind == yamlv3.AliasNode {
		return fitsConfigBudget(node.Alias, depth+1, budget)
	}
	for _, child := range node.Content {
		if !fitsConfigBudget(child, depth+1, budget) {
			return false
		}
	}
	return true
}

// decodeConfigObject preserves numbers from JSON in the custom resource.
func decodeConfigObject(raw []byte) (map[string]any, error) {
	var config map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&config); err != nil {
		return nil, err
	}
	if config == nil {
		return nil, fmt.Errorf("%s must be a YAML mapping", configField)
	}
	return config, nil
}

// validateConfigMapDataSelector checks the reference format. The exporter reads the CSV itself.
func validateConfigMapDataSelector(selector string) error {
	selectedNamespace, name, ok := strings.Cut(selector, ":")
	selectedNamespace, name = strings.TrimSpace(selectedNamespace), strings.TrimSpace(name)
	if !ok || len(validation.IsDNS1123Label(selectedNamespace)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return fmt.Errorf("%s and --configmap-data require a valid namespace:name ConfigMap selector", configMapDataEnvName)
	}
	return nil
}
