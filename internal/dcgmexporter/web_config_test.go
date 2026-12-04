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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestValidateWebConfigSelector checks the Secret name and key the Operator needs to mount the
// web policy.
func TestValidateWebConfigSelector(t *testing.T) {
	selector := &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "web-config-v1"},
		Key:                  "web.yaml",
	}
	require.NoError(t, ValidateWebConfigSelector(selector))
	selector.Optional = new(true)
	require.ErrorContains(t, ValidateWebConfigSelector(selector), "optional must be false")
	selector.Optional = nil
	selector.Key = ".."
	require.ErrorContains(t, ValidateWebConfigSelector(selector), "single Secret data key")
	selector.Key = "valid.yaml"
	selector.Name = "invalid/name"
	require.ErrorContains(t, ValidateWebConfigSelector(selector), "valid Secret name")
}

// TestResolveWebConfig checks that the referenced web policy exists and contains data.
func TestResolveWebConfig(t *testing.T) {
	selector := &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "web-config-v1"},
		Key:                  "web.yaml",
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: selector.Name, Namespace: "operator"},
		Data:       map[string][]byte{selector.Key: []byte("private-web-config")},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()

	resolved, err := ResolveWebConfig(context.Background(), reader, "operator", selector)
	require.NoError(t, err)
	assert.Equal(t, &WebConfigReference{Name: selector.Name}, resolved)

	selector.Key = "missing.yaml"
	_, err = ResolveWebConfig(context.Background(), reader, "operator", selector)
	require.ErrorContains(t, err, "key \"missing.yaml\" was not found")
	assert.NotContains(t, err.Error(), "private-web-config")
	selector.Key = "empty.yaml"
	secret.Data[selector.Key] = []byte{}
	require.NoError(t, reader.Update(context.Background(), secret))
	_, err = ResolveWebConfig(context.Background(), reader, "operator", selector)
	require.ErrorContains(t, err, "key \"empty.yaml\" is empty")
}
