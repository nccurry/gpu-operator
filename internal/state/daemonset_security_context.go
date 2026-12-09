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

package state

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// renderWithDaemonSetSecurityContext applies GPUCluster's shared Pod settings before sync.
func (s *stateSkel) renderWithDaemonSetSecurityContext(
	ctx context.Context, data any, securityContext *corev1.PodSecurityContext,
) ([]*unstructured.Unstructured, error) {
	objects, err := s.renderObjects(ctx, data)
	if err != nil || securityContext == nil {
		return objects, err
	}

	fields, err := runtime.DefaultUnstructuredConverter.ToUnstructured(securityContext)
	if err != nil {
		return nil, fmt.Errorf("encode DaemonSet Pod security context: %w", err)
	}
	for _, object := range objects {
		if object.GroupVersionKind() != appsv1.SchemeGroupVersion.WithKind("DaemonSet") {
			continue
		}
		if err := unstructured.SetNestedMap(object.Object, fields, "spec", "template", "spec", "securityContext"); err != nil {
			return nil, fmt.Errorf("set %s Pod security context: %w", object.GetName(), err)
		}
	}
	return objects, nil
}
