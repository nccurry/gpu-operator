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

	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

const configField = "dcgmExporter.config"

// splitConfig separates Operator selectors from exporter options.
func splitConfig(spec *gpuv1.DCGMExporterSpec) (map[string]any, any, string, error) {
	if spec.Config == nil {
		return nil, nil, "", nil
	}

	var overlay map[string]any
	decoder := json.NewDecoder(bytes.NewReader(spec.Config.Raw))
	decoder.UseNumber()
	if err := decoder.Decode(&overlay); err != nil || overlay == nil {
		return nil, nil, "", fmt.Errorf("%s must be a YAML mapping", configField)
	}

	csvName, exists := overlay["name"]
	name, ok := csvName.(string)
	if exists && !ok {
		return nil, nil, "", fmt.Errorf("%s.name must be a ConfigMap name", configField)
	}

	selector, hasSelector := overlay["configMap"]
	delete(overlay, "name")
	delete(overlay, "create")
	delete(overlay, "data")
	delete(overlay, "configMap")

	if hasSelector {
		if len(overlay) != 0 {
			return nil, nil, "", fmt.Errorf("%s must use either direct exporter options or configMap", configField)
		}
		if selector == nil {
			return nil, nil, "", fmt.Errorf("%s.configMap must contain a name and key", configField)
		}
	}

	return overlay, selector, name, nil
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

	var overlay map[string]any
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&overlay); err != nil || overlay == nil {
		return nil, fmt.Errorf("%s ConfigMap %q key %q must contain a YAML mapping", configField, name, key)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s ConfigMap %q key %q must contain a single YAML mapping", configField, name, key)
	}
	for _, field := range []string{"configMap", "name", "create", "data"} {
		if _, exists := overlay[field]; exists {
			return nil, fmt.Errorf("%s ConfigMap %q contains Operator field %q", configField, name, field)
		}
	}

	return overlay, nil
}
