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
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WebConfigReference contains the validated Secret selected for exporter web TLS and auth.
type WebConfigReference struct {
	Name string
}

// Volume returns the shared read-only Secret projection for the exporter web config.
func (config WebConfigReference) Volume() corev1.Volume {
	return corev1.Volume{
		Name: WebConfigVolumeName,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: config.Name, DefaultMode: new(int32(0440)),
		}},
	}
}

// WebConfigVolumeMount mounts the web policy and its certificate files together.
func WebConfigVolumeMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: WebConfigVolumeName, ReadOnly: true, MountPath: WebConfigDirectory}
}

// ValidateWebConfigSelector checks selector requirements that older CRDs may not enforce.
func ValidateWebConfigSelector(selector *corev1.SecretKeySelector) error {
	if selector == nil {
		return nil
	}
	if selector.Name == "" {
		return fmt.Errorf("dcgmExporter.webConfig.name is required")
	}
	if len(validation.IsDNS1123Subdomain(selector.Name)) != 0 {
		return fmt.Errorf("dcgmExporter.webConfig.name must be a valid Secret name")
	}
	if selector.Key == "" {
		return fmt.Errorf("dcgmExporter.webConfig.key is required")
	}
	if len(validation.IsConfigMapKey(selector.Key)) != 0 {
		return fmt.Errorf("dcgmExporter.webConfig.key must be a single Secret data key")
	}
	if selector.Optional != nil && *selector.Optional {
		return fmt.Errorf("dcgmExporter.webConfig.optional must be false")
	}
	return nil
}

// ResolveWebConfig verifies the selected key exists without returning or logging Secret contents.
func ResolveWebConfig(ctx context.Context, reader client.Reader, namespace string, selector *corev1.SecretKeySelector) (*WebConfigReference, error) {
	if selector == nil {
		return nil, nil
	}
	if err := ValidateWebConfigSelector(selector); err != nil {
		return nil, err
	}

	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: namespace, Name: selector.Name}
	if err := reader.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("dcgmExporter.webConfig Secret %q was not found in the Operator namespace", selector.Name)
		}
		return nil, fmt.Errorf("read dcgmExporter.webConfig Secret %q in the Operator namespace: %w", selector.Name, err)
	}
	data, found := secret.Data[selector.Key]
	if !found {
		return nil, fmt.Errorf("dcgmExporter.webConfig key %q was not found in Secret %q", selector.Key, selector.Name)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("dcgmExporter.webConfig key %q is empty in Secret %q", selector.Key, selector.Name)
	}
	return &WebConfigReference{Name: selector.Name}, nil
}

// WebConfigFilePathForKey returns the path of a key projected from the web config Secret.
func WebConfigFilePathForKey(key string) string {
	return WebConfigDirectory + "/" + key
}
