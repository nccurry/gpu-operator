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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	gpuv1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
)

// daemonSetRolloutRenderer is implemented by the GPUCluster operand states.
type daemonSetRolloutRenderer interface {
	getManifestObjects(context.Context, *gpuv1alpha1.GPUCluster, InfoCatalog) ([]*unstructured.Unstructured, error)
}

// TestGPUClusterDaemonSetRollout renders the shared settings through each operand.
func TestGPUClusterDaemonSetRollout(t *testing.T) {
	states := map[string]func(*testing.T) daemonSetRolloutRenderer{
		"standalone DCGM": func(t *testing.T) daemonSetRolloutRenderer { return newTestDCGMState(t) },
		"DCGM exporter":   func(t *testing.T) daemonSetRolloutRenderer { return newTestDCGMExporterState(t, false) },
		"DRA plugin":      func(t *testing.T) daemonSetRolloutRenderer { return newTestDRAState(t) },
		"DRA validator":   func(t *testing.T) daemonSetRolloutRenderer { return newTestDRAValidationState(t) },
	}

	for name, newState := range states {
		t.Run(name, func(t *testing.T) {
			state := newState(t)
			cr := exporterCR(&gpuv1.DCGMExporterSpec{})
			cr.Spec.DCGM = &gpuv1.DCGMSpec{Enabled: new(true)}
			catalog := draSupportedCatalog()

			// With no override, the DRA workloads keep their 100% limit.
			objects, err := state.getManifestObjects(t.Context(), cr, catalog)
			require.NoError(t, err)
			defaultStrategy := findDaemonSet(t, objects).Spec.UpdateStrategy
			assert.Equal(t, appsv1.RollingUpdateDaemonSetStrategyType, defaultStrategy.Type)
			if name == "DRA plugin" || name == "DRA validator" {
				require.NotNil(t, defaultStrategy.RollingUpdate)
				assert.Equal(t, new(intstr.FromString("100%")), defaultStrategy.RollingUpdate.MaxUnavailable)
			} else {
				assert.Nil(t, defaultStrategy.RollingUpdate)
			}

			for _, limit := range []intstr.IntOrString{intstr.FromInt(2), intstr.FromString("25%")} {
				cr.Spec.Daemonsets.RollingUpdate = &gpuv1.RollingUpdateSpec{MaxUnavailable: limit.String()}
				objects, err := state.getManifestObjects(t.Context(), cr, catalog)
				require.NoError(t, err)
				strategy := findDaemonSet(t, objects).Spec.UpdateStrategy
				require.NotNil(t, strategy.RollingUpdate)
				assert.Equal(t, &limit, strategy.RollingUpdate.MaxUnavailable)
			}

			cr.Spec.Daemonsets.RollingUpdate.MaxUnavailable = "101%"
			_, err = state.getManifestObjects(t.Context(), cr, catalog)
			require.ErrorContains(t, err, "daemonsets.rollingUpdate.maxUnavailable")

			// OnDelete takes precedence over a rolling-update limit.
			cr.Spec.Daemonsets.UpdateStrategy = "OnDelete"
			objects, err = state.getManifestObjects(t.Context(), cr, catalog)
			require.NoError(t, err)
			assert.Equal(t, appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType},
				findDaemonSet(t, objects).Spec.UpdateStrategy)

			cr.Spec.Daemonsets.RollingUpdate = nil
			cr.Spec.Daemonsets.UpdateStrategy = "RollingUpdate"
			objects, err = state.getManifestObjects(t.Context(), cr, catalog)
			require.NoError(t, err)
			assert.Equal(t, defaultStrategy, findDaemonSet(t, objects).Spec.UpdateStrategy)
		})
	}
}
