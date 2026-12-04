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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	yamlv3 "go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const (
	configField      = "dcgmExporter.config"
	metricsConfigKey = "dcgm-metrics.csv"
	configMapDataKey = "metrics"
)

// splitConfig separates Operator selectors from exporter options.
func splitConfig(spec *gpuv1.DCGMExporterSpec) (map[string]any, any, *string, error) {
	if spec.Config == nil {
		return nil, nil, nil, nil
	}

	overlay, err := decodeConfigObject(spec.Config.Raw)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%s must be a YAML mapping", configField)
	}

	csvName, exists := overlay["name"]
	name, ok := csvName.(string)
	if exists && (!ok || name != "" && len(validation.IsDNS1123Subdomain(name)) != 0) {
		return nil, nil, nil, fmt.Errorf("%s.name must be a valid ConfigMap name", configField)
	}

	selector, hasSelector := overlay["configMap"]
	delete(overlay, "name")
	delete(overlay, "create")
	delete(overlay, "data")
	delete(overlay, "configMap")

	if hasSelector {
		if len(overlay) != 0 {
			return nil, nil, nil, fmt.Errorf("%s must use either direct exporter options or configMap", configField)
		}
		if selector == nil {
			return nil, nil, nil, fmt.Errorf("%s.configMap must contain a name and key", configField)
		}
	}

	if exists {
		return overlay, selector, &name, nil
	}
	return overlay, selector, nil, nil
}

// readConfigOverlay reads a pinned revision from the Operator namespace.
func readConfigOverlay(ctx context.Context, reader client.Reader, namespace string, selector any) (map[string]any, error) {
	ref, ok := selector.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s.configMap must contain a name and key", configField)
	}
	name, _ := ref["name"].(string)
	key, _ := ref["key"].(string)
	if name == "" || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return nil, fmt.Errorf("%s.configMap.name must be a valid ConfigMap name", configField)
	}
	if len(validation.IsConfigMapKey(key)) != 0 {
		return nil, fmt.Errorf("%s.configMap.key must be a valid ConfigMap key", configField)
	}
	if len(ref) != 2 {
		return nil, fmt.Errorf("%s.configMap accepts only name and key", configField)
	}

	configMap := &corev1.ConfigMap{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, configMap); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%s ConfigMap %q was not found in the Operator namespace", configField, name)
		}
		return nil, fmt.Errorf("read %s ConfigMap %q in the Operator namespace: %w", configField, name, err)
	}
	if configMap.Immutable == nil || !*configMap.Immutable {
		return nil, fmt.Errorf("%s ConfigMap %q must be immutable", configField, name)
	}

	data, found := configMap.BinaryData[key]
	if text, inData := configMap.Data[key]; inData {
		data, found = []byte(text), true
	}
	if !found {
		return nil, fmt.Errorf("%s key %q was not found in ConfigMap %q", configField, key, name)
	}

	var mapping map[string]any
	decoder := yamlv3.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&mapping); err != nil || mapping == nil {
		return nil, fmt.Errorf("%s ConfigMap %q key %q must contain a YAML mapping", configField, name, key)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s ConfigMap %q key %q must contain a single YAML mapping", configField, name, key)
	}
	// Use the same YAML scalar conversion as a Kubernetes client submitting the CR.
	raw, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, fmt.Errorf("%s ConfigMap %q key %q must contain a YAML mapping", configField, name, key)
	}
	overlay, err := decodeConfigObject(raw)
	if err != nil {
		return nil, fmt.Errorf("%s ConfigMap %q key %q must contain a YAML mapping", configField, name, key)
	}
	for _, field := range []string{"configMap", "name", "create", "data"} {
		if _, exists := overlay[field]; exists {
			return nil, fmt.Errorf("%s ConfigMap %q contains Operator field %q", configField, name, field)
		}
	}

	return overlay, nil
}

// decodeConfigObject preserves numbers from either normalized source.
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

// validateMetricsConfigMap checks the selected key before the exporter workload changes.
func validateMetricsConfigMap(ctx context.Context, reader client.Reader, namespace, name, key string, allowBinary bool) error {
	field := configField + ".name"
	if !allowBinary {
		field = configMapDataEnvName + " or --configmap-data"
	}

	configMap := &corev1.ConfigMap{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, configMap); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%s selects a metrics ConfigMap that was not found in the Operator namespace", field)
		}
		return fmt.Errorf("read the metrics ConfigMap selected by %s: %w", field, err)
	}
	_, hasData := configMap.Data[key]
	_, hasBinary := configMap.BinaryData[key]
	if !hasData && (!allowBinary || !hasBinary) {
		return fmt.Errorf("%s selects a ConfigMap missing the %q key", field, key)
	}
	return nil
}

// validateConfigMapData checks the legacy API selector in the namespace the Operator owns.
func validateConfigMapData(ctx context.Context, reader client.Reader, namespace, selector string) error {
	selectedNamespace, name, ok := strings.Cut(selector, ":")
	selectedNamespace, name = strings.TrimSpace(selectedNamespace), strings.TrimSpace(name)
	if !ok || len(validation.IsDNS1123Label(selectedNamespace)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
		return fmt.Errorf("%s and --configmap-data require a valid namespace:name ConfigMap selector", configMapDataEnvName)
	}
	if selectedNamespace != namespace {
		// A user may have granted access outside the Operator namespace.
		return nil
	}
	return validateMetricsConfigMap(ctx, reader, namespace, name, configMapDataKey, false)
}
