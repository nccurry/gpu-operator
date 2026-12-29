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
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	resourcev1 "k8s.io/api/resource/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	nvidiav1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	nvidiav1alpha1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1alpha1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/dcgmexporter"
)

const dcgmExporterManifestDir = "../../manifests/state-dcgm-exporter"

// restMapperWithServiceMonitor returns a RESTMapper that serves the ServiceMonitor kind when
// present is true, and an empty one otherwise (simulating a cluster without the Prometheus Operator).
func restMapperWithServiceMonitor(present bool) meta.RESTMapper {
	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: "monitoring.coreos.com", Version: "v1"}})
	if present {
		m.Add(schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "ServiceMonitor"},
			meta.RESTScopeNamespace)
	}
	return m
}

func newTestDCGMExporterState(t *testing.T, serviceMonitorCRD bool) *configurableState {
	t.Helper()
	// Exporters before 4.10 take their settings from env vars, as on main.
	t.Setenv("DCGM_EXPORTER_IMAGE", "nvcr.io/nvidia/k8s/dcgm-exporter:4.9.0")
	client := fake.NewClientBuilder().
		WithRESTMapper(restMapperWithServiceMonitor(serviceMonitorCRD)).
		Build()
	s, err := NewStateDCGMExporter(client, "test-operator", runtime.NewScheme(), dcgmExporterManifestDir)
	require.NoError(t, err)
	return s.(*dcgmExporterState).configurableState
}

// exporterCR returns a sample CR with dcgm-exporter enabled and the given exporter spec.
func exporterCR(spec *nvidiav1.DCGMExporterSpec) *nvidiav1alpha1.GPUCluster {
	cr := sampleGPUCluster()
	cr.Spec.DCGMExporter = spec
	return cr
}

func TestDCGMExporterEnabledByDefault(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	// Enabled nil -> enabled by default for the exporter.
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.5.3"})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	kinds := kindCounts(objs)
	assert.Equal(t, 1, kinds["ServiceAccount"])
	assert.Equal(t, 1, kinds["Role"])
	assert.Equal(t, 1, kinds["RoleBinding"])
	assert.Equal(t, 1, kinds["ResourceClaimTemplate"])
	assert.Equal(t, 1, kinds["DaemonSet"])
	assert.Equal(t, 1, kinds["Service"])
	// DRA attribution needs the ResourceSlice informer, so the read ClusterRole is
	// always bound. No ServiceMonitor by default.
	assert.Equal(t, 1, kinds["ClusterRole"])
	assert.Equal(t, 1, kinds["ClusterRoleBinding"])
	assert.Equal(t, 0, kinds["ServiceMonitor"])

	claimHasAdminAccess(t, findByKind(objs, "ResourceClaimTemplate"))

	ds := findDaemonSet(t, objs)
	podSpec := ds.Spec.Template.Spec
	assert.Equal(t, "true", podSpec.NodeSelector["nvidia.com/gpu.deploy.dcgm-exporter-dra"])
	require.NotNil(t, podSpec.AutomountServiceAccountToken)
	assert.True(t, *podSpec.AutomountServiceAccountToken)

	ctr := podSpec.Containers[0]
	assert.Equal(t, "nvcr.io/nvidia/k8s/dcgm-exporter:4.5.3", ctr.Image)
	env := envMap(ctr.Env)
	assert.Equal(t, ":9400", env["DCGM_EXPORTER_LISTEN"])
	// Pod attribution on DRA nodes is on by default; pod labels and UID are not.
	assert.Equal(t, "true", env["KUBERNETES_ENABLE_DRA"])
	assert.Equal(t, "true", env["DCGM_EXPORTER_ENABLE_GPU_BIND_UNBIND_WATCH"])
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS")
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID")
	assert.Equal(t, "/etc/dcgm-exporter/default-counters.csv", env["DCGM_EXPORTER_COLLECTORS"])
	// Embedded engine: no remote host-engine env.
	_, hasRemote := env["DCGM_REMOTE_HOSTENGINE_INFO"]
	assert.False(t, hasRemote, "exporter must run embedded when standalone DCGM is disabled")

	require.Len(t, ctr.Resources.Claims, 1)
	assert.Equal(t, "admin-gpus", ctr.Resources.Claims[0].Name)
}

func TestDCGMExporterDisabled(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{Enabled: new(false)})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	assert.Empty(t, objs)
}

func TestDCGMExporterRemoteEngineWhenDCGMEnabled(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{})
	cr.Spec.DCGM = &nvidiav1.DCGMSpec{Enabled: new(true)}

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	env := envMap(ds.Spec.Template.Spec.Containers[0].Env)
	assert.Equal(t, "nvidia-dcgm-dra:5555", env["DCGM_REMOTE_HOSTENGINE_INFO"])
}

func TestDCGMExporterPodMetadataEnrichment(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		EnablePodLabels:        new(true),
		EnablePodUID:           new(true),
		PodLabelAllowlistRegex: []string{"^app$", "^team$"},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	podSpec := ds.Spec.Template.Spec
	env := envMap(podSpec.Containers[0].Env)
	assert.Equal(t, "true", env["DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS"])
	assert.Equal(t, "true", env["DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID"])
	assert.Equal(t, "^app$,^team$", env["DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX"])
}

// Exporter 4.9 refuses to start with pod labels on and no allowlist, and an empty
// allowlist has always meant every label.
func TestDCGMExporterPodLabelAllowlistDefault(t *testing.T) {
	const allowlistEnvName = "DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX"
	testCases := map[string]struct {
		spec *nvidiav1.DCGMExporterSpec
		want []string
	}{
		"expanded config selector preserves the file filter": {
			spec: &nvidiav1.DCGMExporterSpec{
				Env:  []nvidiav1.EnvVar{{Name: "CONFIG_ARG", Value: "--config-file=/site.yaml"}},
				Args: []string{"--kubernetes-enable-pod-labels", "$(CONFIG_ARG)"},
			},
		},
		"escaped selector remains literal": {
			spec: &nvidiav1.DCGMExporterSpec{
				Env:  []nvidiav1.EnvVar{{Name: "CONFIG_ARG", Value: "--config-file=/site.yaml"}},
				Args: []string{"--kubernetes-enable-pod-labels", "$$(CONFIG_ARG)"},
			},
			want: []string{".*"},
		},
		"CLI enables labels through an environment reference": {
			spec: &nvidiav1.DCGMExporterSpec{Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0", Args: []string{"--kubernetes-enable-pod-labels=$(DCGM_EXPORTER_KUBERNETES)"}},
			want: []string{".*"},
		},
		"CLI enables labels through the DRA switch": {
			spec: &nvidiav1.DCGMExporterSpec{Args: []string{"--kubernetes-enable-pod-labels=$(KUBERNETES_ENABLE_DRA)"}},
			want: []string{".*"},
		},
		"user environment references the operator's bind watch switch": {
			spec: &nvidiav1.DCGMExporterSpec{Env: []nvidiav1.EnvVar{
				{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "$(DCGM_EXPORTER_ENABLE_GPU_BIND_UNBIND_WATCH)"},
			}},
			want: []string{".*"},
		},
		"CLI sees the user's final DRA override": {
			spec: &nvidiav1.DCGMExporterSpec{
				EnablePodLabels: new(true),
				Env:             []nvidiav1.EnvVar{{Name: "KUBERNETES_ENABLE_DRA", Value: "false"}},
				Args:            []string{"--kubernetes-enable-pod-labels=$(KUBERNETES_ENABLE_DRA)"},
			},
		},
		"pod labels on without an allowlist": {
			spec: &nvidiav1.DCGMExporterSpec{EnablePodLabels: new(true)},
			want: []string{".*"},
		},
		"pod labels on in env without an allowlist": {
			spec: &nvidiav1.DCGMExporterSpec{Env: []nvidiav1.EnvVar{
				{Name: "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", Value: "true"},
			}},
			want: []string{".*"},
		},
		"leave the file allowlist in effect": {
			spec: &nvidiav1.DCGMExporterSpec{EnablePodLabels: new(true), Env: []nvidiav1.EnvVar{
				{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/config.yaml"},
			}},
		},
		"allowlist set in env": {
			spec: &nvidiav1.DCGMExporterSpec{EnablePodLabels: new(true), Env: []nvidiav1.EnvVar{
				{Name: allowlistEnvName, Value: "^app$"},
			}},
			want: []string{"^app$"},
		},
		"pod labels off": {
			spec: &nvidiav1.DCGMExporterSpec{},
			want: nil,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			objs, err := s.getManifestObjects(context.Background(), exporterCR(tc.spec), draSupportedCatalog())
			require.NoError(t, err)

			var got []string
			for _, env := range findDaemonSet(t, objs).Spec.Template.Spec.Containers[0].Env {
				if env.Name == allowlistEnvName {
					got = append(got, env.Value)
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDCGMExporterCustomMetricsConfig(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		MetricsConfig: &nvidiav1.DCGMExporterMetricsConfig{Name: "0123"},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	env := envMap(ds.Spec.Template.Spec.Containers[0].Env)
	assert.Equal(t, "/etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv", env["DCGM_EXPORTER_COLLECTORS"])

	vol := findVolume(t, ds, "metrics-config")
	require.NotNil(t, vol.ConfigMap)
	assert.Equal(t, "0123", vol.ConfigMap.Name)
	assert.Equal(t, []corev1.KeyToPath{{Key: "dcgm-metrics.csv", Path: "dcgm-metrics.csv"}}, vol.ConfigMap.Items)
	var mounts []corev1.VolumeMount
	for _, mount := range ds.Spec.Template.Spec.Containers[0].VolumeMounts {
		if mount.Name == "metrics-config" {
			mounts = append(mounts, mount)
		}
	}
	assert.Equal(t, []corev1.VolumeMount{
		// Without subPath, so the kubelet updates the CSV when the ConfigMap changes.
		{Name: "metrics-config", ReadOnly: true, MountPath: "/etc/dcgm-exporter/operator/metrics"},
		// The old path, so args that still name it keep working.
		{Name: "metrics-config", ReadOnly: true, MountPath: "/etc/dcgm-exporter/dcgm-metrics.csv", SubPath: "dcgm-metrics.csv"},
	}, mounts)
}

func TestDCGMExporterOldCollectorsPath(t *testing.T) {
	cases := map[string]struct {
		metricsConfig *nvidiav1.DCGMExporterMetricsConfig
		expected      string
	}{
		"custom metrics config rewrites the old path": {
			metricsConfig: &nvidiav1.DCGMExporterMetricsConfig{Name: "custom-dcgm-exporter-metrics"},
			expected:      "/etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv",
		},
		"no custom metrics config keeps the value": {
			expected: "/etc/dcgm-exporter/dcgm-metrics.csv",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{
				MetricsConfig: tc.metricsConfig,
				Env:           []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/dcgm-metrics.csv"}},
			})

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)

			// The user's entry comes after the Operator's, so kubelet uses it.
			env := envMap(findDaemonSet(t, objs).Spec.Template.Spec.Containers[0].Env)
			assert.Equal(t, tc.expected, env["DCGM_EXPORTER_COLLECTORS"])
			assert.Equal(t, "/etc/dcgm-exporter/dcgm-metrics.csv", cr.Spec.DCGMExporter.Env[0].Value, "the CR is not changed")
		})
	}
}

func TestDCGMExporterHPCJobMapping(t *testing.T) {
	cases := map[string]struct {
		directory string
		expected  string
	}{
		"default directory": {
			expected: "/var/lib/dcgm-exporter/job-mapping",
		},
		// Unquoted, " #" starts a YAML comment and cuts the path short.
		"directory with space and hash": {
			directory: "/var/lib/dcgm-exporter/jobs # team",
			expected:  "/var/lib/dcgm-exporter/jobs # team",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{
				HPCJobMapping: &nvidiav1.DCGMExporterHPCJobMappingConfig{
					Enabled:   new(true),
					Directory: tc.directory,
				},
			})

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)

			ds := findDaemonSet(t, objs)
			container := ds.Spec.Template.Spec.Containers[0]
			assert.Equal(t, tc.expected, envMap(container.Env)["DCGM_HPC_JOB_MAPPING_DIR"])
			vol := findVolume(t, ds, "hpc-job-mapping")
			require.NotNil(t, vol.HostPath)
			assert.Equal(t, tc.expected, vol.HostPath.Path)
			assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{
				Name: "hpc-job-mapping", MountPath: tc.expected, ReadOnly: true,
			})
		})
	}
}

func TestDCGMExporterUserEnvOverridesOperatorEnv(t *testing.T) {
	listen := corev1.EnvVar{Name: "DCGM_EXPORTER_LISTEN", Value: ":9400"}
	kubernetes := corev1.EnvVar{Name: "DCGM_EXPORTER_KUBERNETES", Value: "true"}
	collectors := corev1.EnvVar{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/etc/dcgm-exporter/default-counters.csv"}
	nodeName := corev1.EnvVar{Name: "NODE_NAME", ValueFrom: &corev1.EnvVarSource{
		FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"},
	}}
	dra := corev1.EnvVar{Name: "KUBERNETES_ENABLE_DRA", Value: "true"}
	watch := corev1.EnvVar{Name: "DCGM_EXPORTER_ENABLE_GPU_BIND_UNBIND_WATCH", Value: "true"}

	tests := map[string]struct {
		version string
		env     []nvidiav1.EnvVar
		want    []corev1.EnvVar
	}{
		// The Service and probes use the Operator's listener, so the user's is dropped.
		"managed variable": {
			env:  []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_LISTEN", Value: ":9500"}},
			want: []corev1.EnvVar{listen, kubernetes, collectors, nodeName, dra, watch},
		},
		"HPC directory while HPC job mapping is off": {
			env: []nvidiav1.EnvVar{{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: "/custom/hpc"}},
			want: []corev1.EnvVar{listen, kubernetes, collectors, nodeName, dra, watch,
				{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: "/custom/hpc"},
			},
		},
		"variable set from a field reference": {
			env: []nvidiav1.EnvVar{{Name: "NODE_NAME", Value: "node-a"}},
			want: []corev1.EnvVar{listen, kubernetes, collectors, dra, watch,
				{Name: "NODE_NAME", Value: "node-a"},
			},
		},
		"new variable": {
			env: []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"}},
			want: []corev1.EnvVar{listen, kubernetes, collectors, nodeName, dra, watch,
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
			},
		},
		"collectors use a directory built from its previous value": {
			env: []nvidiav1.EnvVar{
				{Name: "COUNTER_DIR", Value: "/etc"},
				{Name: "COUNTER_DIR", Value: "$(COUNTER_DIR)/dcgm-exporter"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_DIR)/custom.csv"},
			},
			want: []corev1.EnvVar{listen, kubernetes, nodeName, dra, watch,
				{Name: "COUNTER_DIR", Value: "/etc"},
				{Name: "COUNTER_DIR", Value: "$(COUNTER_DIR)/dcgm-exporter"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_DIR)/custom.csv"},
			},
		},
		// The kubelet expands $(COUNTER_FILE) only if COUNTER_FILE comes earlier in the list.
		"override refers to an earlier user variable": {
			env: []nvidiav1.EnvVar{
				{Name: "COUNTER_FILE", Value: "/x.csv"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_FILE)"},
			},
			want: []corev1.EnvVar{listen, kubernetes, nodeName, dra, watch,
				{Name: "COUNTER_FILE", Value: "/x.csv"},
				{Name: "DCGM_EXPORTER_COLLECTORS", Value: "$(COUNTER_FILE)"},
			},
		},
		// Exporters from 4.10 get the listener from the generated config, and the config
		// file setting stays last so nothing after it can replace it.
		"exporter that reads the generated config": {
			version: "4.10.0",
			env: []nvidiav1.EnvVar{
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9500"},
				{Name: "NODE_NAME", Value: "node-a"},
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
			},
			want: []corev1.EnvVar{
				{Name: "NODE_NAME", Value: "node-a"},
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
				{Name: dcgmexporter.ConfigFileEnvName, Value: dcgmexporter.ConfigFilePath},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			if tc.version != "" {
				t.Setenv("DCGM_EXPORTER_IMAGE", "nvcr.io/nvidia/k8s/dcgm-exporter:"+tc.version)
			}
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{Env: tc.env})

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)

			assert.Equal(t, tc.want, findDaemonSet(t, objs).Spec.Template.Spec.Containers[0].Env)
		})
	}
}

func TestDCGMExporterServiceMonitorSkippedWithoutCRD(t *testing.T) {
	s := newTestDCGMExporterState(t, false) // ServiceMonitor CRD not served
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{ServiceMonitorConfig: nvidiav1.ServiceMonitorConfig{Enabled: new(true)}},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	assert.Equal(t, 0, kindCounts(objs)["ServiceMonitor"],
		"ServiceMonitor must be skipped when the Prometheus Operator CRD is absent")
}

func TestDCGMExporterServiceMonitorRendered(t *testing.T) {
	s := newTestDCGMExporterState(t, true) // ServiceMonitor CRD served
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{ServiceMonitorConfig: nvidiav1.ServiceMonitorConfig{
			Enabled:  new(true),
			Interval: "15s",
		}},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	sm := findByKind(objs, "ServiceMonitor")
	require.NotNil(t, sm, "ServiceMonitor must render when the CRD is served and it is enabled")
	assert.Equal(t, "nvidia-dcgm-exporter-dra", sm.GetName())
}

// newTestDCGMExporterSyncState returns the exporter state with a client that can store
// every object it renders, for tests that call Sync. Optional funcs intercept client calls.
func newTestDCGMExporterSyncState(t *testing.T, serviceMonitorCRD bool, funcs ...interceptor.Funcs) (State, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		appsv1.AddToScheme, corev1.AddToScheme, rbacv1.AddToScheme, resourcev1.AddToScheme,
		nvidiav1alpha1.AddToScheme, promv1.AddToScheme, apiextensionsv1.AddToScheme,
	} {
		require.NoError(t, add(scheme))
	}
	builder := fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(restMapperWithServiceMonitor(serviceMonitorCRD))
	if serviceMonitorCRD {
		builder = builder.WithObjects(&apiextensionsv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: consts.ServiceMonitorCRDName},
		})
	}
	for _, f := range funcs {
		builder = builder.WithInterceptorFuncs(f)
	}
	k8sClient := builder.Build()
	s, err := NewStateDCGMExporter(k8sClient, "test-operator", scheme, dcgmExporterManifestDir)
	require.NoError(t, err)
	return s, k8sClient
}

// TestDCGMExporterSyncWithoutServiceMonitorCRD covers the default install, where the
// ServiceMonitor is disabled and the Prometheus Operator CRDs may not exist.
func TestDCGMExporterSyncWithoutServiceMonitorCRD(t *testing.T) {
	// Without the CRD, reading a ServiceMonitor would repeat API discovery on every reconcile.
	s, _ := newTestDCGMExporterSyncState(t, false, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			_, typed := obj.(*promv1.ServiceMonitor)
			if typed || obj.GetObjectKind().GroupVersionKind().Kind == "ServiceMonitor" {
				t.Errorf("read ServiceMonitor %s without its CRD", key)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
	})

	_, err := s.Sync(t.Context(), cr, draSupportedCatalog())
	require.NoError(t, err)
}

func TestDCGMExporterDisabledMonitorLookup(t *testing.T) {
	for _, lookupErr := range []error{&meta.NoKindMatchError{GroupKind: serviceMonitorGVK.GroupKind()}, assert.AnError} {
		s, _ := newTestDCGMExporterSyncState(t, true, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == dcgmExporterServiceMonitorName {
					if _, ok := obj.(*promv1.ServiceMonitor); ok || obj.GetObjectKind().GroupVersionKind() == serviceMonitorGVK {
						return lookupErr
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		cr := exporterCR(&nvidiav1.DCGMExporterSpec{
			Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
		})
		_, err := s.Sync(t.Context(), cr, draSupportedCatalog())
		if meta.IsNoMatchError(lookupErr) {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, lookupErr)
		}
	}
}

// TestDCGMExporterRemovesDisabledServiceMonitor checks that disabling scraping, or removing
// the serviceMonitor block, removes the Operator's monitor and keeps one managed by the user.
func TestDCGMExporterRemovesDisabledServiceMonitor(t *testing.T) {
	disable := map[string]func(*nvidiav1.DCGMExporterSpec){
		"disabled":      func(spec *nvidiav1.DCGMExporterSpec) { spec.ServiceMonitor.Enabled = new(false) },
		"block removed": func(spec *nvidiav1.DCGMExporterSpec) { spec.ServiceMonitor = nil },
	}
	for name, turnOff := range disable {
		t.Run(name, func(t *testing.T) { testRemovesDisabledServiceMonitor(t, turnOff) })
	}
}

func testRemovesDisabledServiceMonitor(t *testing.T, turnOff func(*nvidiav1.DCGMExporterSpec)) {
	const namespace = "test-operator"

	s, k8sClient := newTestDCGMExporterSyncState(t, true)

	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Repository:     "nvcr.io/nvidia/k8s",
		Image:          "dcgm-exporter",
		Version:        "4.9.0",
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{ServiceMonitorConfig: nvidiav1.ServiceMonitorConfig{Enabled: new(true)}},
	})
	cr.UID = "exporter-owner"
	ctx := t.Context()
	catalog := draSupportedCatalog()

	_, err := s.Sync(ctx, cr, catalog)
	require.NoError(t, err)
	key := client.ObjectKey{Namespace: namespace, Name: dcgmExporterServiceMonitorName}
	owned := &promv1.ServiceMonitor{}
	require.NoError(t, k8sClient.Get(ctx, key, owned))
	require.True(t, metav1.IsControlledBy(owned, cr))

	// Leave the exporter running and disable only the ServiceMonitor.
	turnOff(cr.Spec.DCGMExporter)
	_, err = s.Sync(ctx, cr, catalog)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &promv1.ServiceMonitor{})))
	require.NoError(t, k8sClient.Get(ctx, key, &appsv1.DaemonSet{}))

	// A manually managed monitor with the same name is left alone on later reconciles,
	// even when it carries the state label: only the controller reference makes it ours.
	manual := &promv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name: dcgmExporterServiceMonitorName, Namespace: namespace,
			Labels: map[string]string{consts.StateLabel: s.Name()},
		},
		Spec: owned.Spec,
	}
	require.NoError(t, k8sClient.Create(ctx, manual))
	_, err = s.Sync(ctx, cr, catalog)
	require.NoError(t, err)
	remaining := &promv1.ServiceMonitor{}
	require.NoError(t, k8sClient.Get(ctx, key, remaining))
	assert.Equal(t, manual, remaining)
}

// TestDCGMExporterDisabledRemovesServiceMonitor checks that turning the whole exporter off
// removes its ServiceMonitor. The test RESTMapper knows only ServiceMonitor, so the other
// state objects are not checked here.
func TestDCGMExporterDisabledRemovesServiceMonitor(t *testing.T) {
	s, k8sClient := newTestDCGMExporterSyncState(t, true)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Repository:     "nvcr.io/nvidia/k8s",
		Image:          "dcgm-exporter",
		Version:        "4.9.0",
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{ServiceMonitorConfig: nvidiav1.ServiceMonitorConfig{Enabled: new(true)}},
	})
	cr.UID = "exporter-owner"
	ctx := t.Context()
	catalog := draSupportedCatalog()
	key := client.ObjectKey{Namespace: "test-operator", Name: dcgmExporterServiceMonitorName}

	_, err := s.Sync(ctx, cr, catalog)
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(ctx, key, &promv1.ServiceMonitor{}))

	cr.Spec.DCGMExporter.Enabled = new(false)
	_, err = s.Sync(ctx, cr, catalog)
	require.NoError(t, err)
	assert.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &promv1.ServiceMonitor{})))
}

// TestDCGMExporterServiceMonitorDeleteError checks that a failed delete keeps the state
// NotReady, and that a conflict, when the monitor changed, is not an error.
func TestDCGMExporterServiceMonitorDeleteError(t *testing.T) {
	gr := schema.GroupResource{Group: "monitoring.coreos.com", Resource: "servicemonitors"}
	testCases := map[string]struct {
		deleteErr error
		wantErr   string
	}{
		"failed delete":    {deleteErr: apierrors.NewInternalError(assert.AnError), wantErr: "failed to remove disabled dcgm-exporter ServiceMonitor"},
		"replaced monitor": {deleteErr: apierrors.NewConflict(gr, dcgmExporterServiceMonitorName, assert.AnError)},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			var attempted bool
			s, k8sClient := newTestDCGMExporterSyncState(t, true, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*unstructured.Unstructured); ok && obj.GetObjectKind().GroupVersionKind().Kind == "ServiceMonitor" {
						attempted = true
						options := (&client.DeleteOptions{}).ApplyOptions(opts)
						require.NotNil(t, options.Preconditions)
						require.NotEmpty(t, obj.GetUID())
						require.Equal(t, new(obj.GetUID()), options.Preconditions.UID)
						require.Equal(t, new(obj.GetResourceVersion()), options.Preconditions.ResourceVersion)
						return tc.deleteErr
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{
				Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
				ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{ServiceMonitorConfig: nvidiav1.ServiceMonitorConfig{Enabled: new(true)}},
			})
			cr.UID = "exporter-owner"
			_, err := s.Sync(t.Context(), cr, draSupportedCatalog())
			require.NoError(t, err)

			monitor := &promv1.ServiceMonitor{}
			key := client.ObjectKey{Namespace: "test-operator", Name: dcgmExporterServiceMonitorName}
			require.NoError(t, k8sClient.Get(t.Context(), key, monitor))
			monitor.UID = "stored-monitor"
			require.NoError(t, k8sClient.Update(t.Context(), monitor))

			cr.Spec.DCGMExporter.ServiceMonitor.Enabled = new(false)
			syncState, err := s.Sync(t.Context(), cr, draSupportedCatalog())
			require.True(t, attempted)
			assert.Equal(t, SyncState(SyncStateNotReady), syncState)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestDCGMExporterServiceMonitorEndpoint(t *testing.T) {
	s := newTestDCGMExporterState(t, true)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{
			ServiceMonitorConfig: nvidiav1.ServiceMonitorConfig{
				Enabled: new(true),
				Relabelings: []*promv1.RelabelConfig{{
					Action:       "replace",
					Regex:        "(.*)",
					SourceLabels: []promv1.LabelName{"__meta_kubernetes_pod_node_name"},
					TargetLabel:  "instance",
				}},
				MetricRelabelings: []*promv1.RelabelConfig{{
					Action:       "replace",
					Regex:        "(.+)",
					SourceLabels: []promv1.LabelName{"exported_namespace"},
					TargetLabel:  "namespace",
				}},
			},
			Scheme:    new(promv1.SchemeHTTPS),
			TLSConfig: &promv1.SafeTLSConfig{ServerName: new("dcgm-exporter")},
			BasicAuth: &promv1.BasicAuth{
				Username: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "scrape-auth"}, Key: "username"},
				Password: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "scrape-auth"}, Key: "password"},
			},
		},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	sm := findByKind(objs, "ServiceMonitor")
	require.NotNil(t, sm)

	endpoints, _, err := unstructured.NestedSlice(sm.Object, "spec", "endpoints")
	require.NoError(t, err)
	require.Len(t, endpoints, 1)
	endpoint := endpoints[0].(map[string]any)

	relabelings, ok := endpoint["relabelings"].([]any)
	require.True(t, ok, "relabelings must be rendered")
	require.Len(t, relabelings, 1)
	assert.Equal(t, "instance", relabelings[0].(map[string]any)["targetLabel"])

	metricRelabelings, ok := endpoint["metricRelabelings"].([]any)
	require.True(t, ok, "metricRelabelings must be rendered")
	require.Len(t, metricRelabelings, 1)
	assert.Equal(t, "namespace", metricRelabelings[0].(map[string]any)["targetLabel"])

	// Compare as typed objects, because JSON keeps empty structs such as tlsConfig.ca.
	var typed promv1.ServiceMonitor
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(sm.Object, &typed))
	assert.Equal(t, cr.Spec.DCGMExporter.ServiceMonitor.Scheme, typed.Spec.Endpoints[0].Scheme)
	assert.Equal(t, &promv1.TLSConfig{SafeTLSConfig: *cr.Spec.DCGMExporter.ServiceMonitor.TLSConfig}, typed.Spec.Endpoints[0].TLSConfig)
	assert.Equal(t, cr.Spec.DCGMExporter.ServiceMonitor.BasicAuth, typed.Spec.Endpoints[0].BasicAuth)
}

func TestDCGMExporterServiceAnnotations(t *testing.T) {
	cases := map[string]struct {
		annotations map[string]string
		expected    map[string]string
	}{
		"default annotations": {
			expected: map[string]string{"prometheus.io/scrape": "true"},
		},
		"merge custom annotations": {
			annotations: map[string]string{
				"prometheus.io/port": "9500",
				"prometheus.io/path": "/metrics",
			},
			expected: map[string]string{
				"prometheus.io/scrape": "true",
				"prometheus.io/port":   "9500",
				"prometheus.io/path":   "/metrics",
			},
		},
		"override default scrape annotation": {
			annotations: map[string]string{"prometheus.io/scrape": "false"},
			expected:    map[string]string{"prometheus.io/scrape": "false"},
		},
		"override default scrape annotation with empty value": {
			annotations: map[string]string{"prometheus.io/scrape": ""},
			expected:    map[string]string{"prometheus.io/scrape": ""},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			podAnnotations := map[string]string{"prometheus.io/port": "9600"}
			spec := &nvidiav1.DCGMExporterSpec{Annotations: podAnnotations}
			if tc.annotations != nil {
				spec.ServiceSpec = &nvidiav1.DCGMExporterServiceConfig{Annotations: tc.annotations}
			}
			cr := exporterCR(spec)
			for range 2 {
				objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
				require.NoError(t, err)
				svc := findByKind(objs, "Service")
				require.NotNil(t, svc)
				assert.Equal(t, tc.expected, svc.GetAnnotations())
				assert.Equal(t, podAnnotations, findDaemonSet(t, objs).Spec.Template.Annotations)
			}
		})
	}
}

func TestDCGMExporterServiceType(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceSpec: &nvidiav1.DCGMExporterServiceConfig{
			Type:                  corev1.ServiceTypeNodePort,
			InternalTrafficPolicy: ptr.To(corev1.ServiceInternalTrafficPolicyLocal),
		},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	svc := findByKind(objs, "Service")
	require.NotNil(t, svc)
	svcType, _, _ := unstructured.NestedString(svc.Object, "spec", "type")
	assert.Equal(t, "NodePort", svcType)
	itpValue, _, _ := unstructured.NestedString(svc.Object, "spec", "internalTrafficPolicy")
	assert.Equal(t, "Local", itpValue)
}

// TestDCGMExporterConfigModes checks that exporters before 4.10 keep the manifest's env
// vars and /health probes, and that later exporters read the generated config file and
// use the health listener.
func TestDCGMExporterConfigModes(t *testing.T) {
	operatorEnv := []string{
		"DCGM_EXPORTER_LISTEN", "DCGM_EXPORTER_KUBERNETES", "DCGM_EXPORTER_COLLECTORS",
		"DCGM_REMOTE_HOSTENGINE_INFO", "DCGM_HPC_JOB_MAPPING_DIR", "KUBERNETES_ENABLE_DRA",
		"DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS", "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID",
		"DCGM_EXPORTER_KUBERNETES_POD_LABEL_ALLOWLIST_REGEX",
	}

	tests := map[string]struct {
		version     string
		hostNetwork bool
		webConfig   bool
		wantLegacy  bool
	}{
		"4.8":                      {version: "4.8.4", wantLegacy: true},
		"4.8 paired":               {version: "4.6.0-4.8.3-ubuntu22.04", wantLegacy: true},
		"4.9":                      {version: "4.9.0", wantLegacy: true},
		"4.9 on the host network":  {version: "4.9.0", hostNetwork: true, wantLegacy: true},
		"4.10":                     {version: "4.10.0"},
		"4.10 on the host network": {version: "4.10.0", hostNetwork: true},
		"4.10 with a web config":   {version: "4.10.0", webConfig: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			userEnv := []nvidiav1.EnvVar{
				{Name: "DCGM_EXPORTER_LISTEN", Value: ":9500"},
				{Name: "DCGM_EXPORTER_INTERVAL", Value: "10000"},
				{Name: "DCGM_HPC_JOB_MAPPING_DIR", Value: "/custom/hpc"},
			}
			if test.wantLegacy {
				// Refused from 4.10, so only older exporters get it.
				userEnv = append(userEnv, nvidiav1.EnvVar{Name: dcgmexporter.ConfigFileEnvName, Value: "/custom.yaml"})
			}
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{
				Repository:      "nvcr.io/nvidia/k8s",
				Image:           "dcgm-exporter",
				Version:         test.version,
				HostNetwork:     &test.hostNetwork,
				EnablePodLabels: new(true),
				HPCJobMapping:   &nvidiav1.DCGMExporterHPCJobMappingConfig{Enabled: new(true)},
				Env:             userEnv,
			})
			if test.webConfig {
				cr.Spec.DCGMExporter.WebConfig = &nvidiav1.DCGMExporterWebConfig{
					Name: "exporter-tls", Key: "web.yaml",
				}
			}
			cr.Spec.DCGM = &nvidiav1.DCGMSpec{Enabled: new(true)}

			objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.NoError(t, err)
			ds := findDaemonSet(t, objs)
			container := ds.Spec.Template.Spec.Containers[0]
			require.Equal(t, test.hostNetwork, ds.Spec.Template.Spec.HostNetwork)
			env := map[string]string{}
			for _, e := range container.Env {
				env[e.Name] = e.Value
			}
			require.Equal(t, "10000", env["DCGM_EXPORTER_INTERVAL"], "other user env vars must reach the exporter")
			configMap := findByKind(objs, "ConfigMap")

			if test.wantLegacy {
				require.Nil(t, configMap)
				require.Equal(t, "nvidia-dcgm-dra:5555", env["DCGM_REMOTE_HOSTENGINE_INFO"])
				require.Equal(t, "true", env["KUBERNETES_ENABLE_DRA"])
				// The Operator manages the listener and, while HPC job mapping is on, the HPC
				// directory; the config file env var passes through before 4.10.
				require.Equal(t, ":9400", env["DCGM_EXPORTER_LISTEN"])
				require.Equal(t, nvidiav1.DefaultDCGMJobMappingDir, env["DCGM_HPC_JOB_MAPPING_DIR"])
				require.Equal(t, "/custom.yaml", env[dcgmexporter.ConfigFileEnvName])
				require.NotContains(t, ds.Spec.Template.Annotations, dcgmexporter.ConfigHashAnnotation)
				require.Equal(t, []corev1.ContainerPort{{Name: "metrics", ContainerPort: 9400}}, container.Ports)
				require.Equal(t, "/health", container.StartupProbe.HTTPGet.Path)
				require.Equal(t, intstr.FromInt32(9400), container.ReadinessProbe.HTTPGet.Port)
				return
			}

			for _, name := range operatorEnv {
				require.NotContains(t, env, name, "env var %s overrides the config file", name)
			}
			// The user's config file would replace the generated one.
			last := container.Env[len(container.Env)-1]
			require.Equal(t, corev1.EnvVar{Name: dcgmexporter.ConfigFileEnvName, Value: dcgmexporter.ConfigFilePath}, last)
			for _, e := range container.Env[:len(container.Env)-1] {
				require.NotEqual(t, dcgmexporter.ConfigFileEnvName, e.Name)
			}

			require.NotNil(t, configMap)
			require.Equal(t, dcgmexporter.ConfigMapName, configMap.GetName())
			data, _, err := unstructured.NestedString(configMap.Object, "data", dcgmexporter.ConfigFileName)
			require.NoError(t, err)
			expected, err := dcgmexporter.RenderConfig(cr.Spec.DCGMExporter, dcgmexporter.Options{
				RemoteHostEngine: "nvidia-dcgm-dra:5555", HostNetwork: test.hostNetwork, EnableDRA: true,
			})
			require.NoError(t, err)
			require.Equal(t, string(expected), data)
			require.Equal(t, dcgmexporter.ConfigHash(expected), ds.Spec.Template.Annotations[dcgmexporter.ConfigHashAnnotation])

			webConfigVolume := corev1.Volume{Name: "web-config", VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: "exporter-tls"},
			}}
			webConfigMount := corev1.VolumeMount{Name: "web-config", ReadOnly: true, MountPath: dcgmexporter.WebConfigDirectory}
			if test.webConfig {
				require.Contains(t, ds.Spec.Template.Spec.Volumes, webConfigVolume)
				require.Contains(t, container.VolumeMounts, webConfigMount)
			} else {
				require.NotContains(t, ds.Spec.Template.Spec.Volumes, webConfigVolume)
				require.NotContains(t, container.VolumeMounts, webConfigMount)
			}

			require.Equal(t, []corev1.ContainerPort{
				{Name: "metrics", ContainerPort: 9400},
				{Name: "health", ContainerPort: 9401},
			}, container.Ports)
			host := ""
			if test.hostNetwork {
				host = "127.0.0.1"
			}
			healthGet := func(path string) corev1.ProbeHandler {
				return corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromString("health"), Host: host}}
			}
			require.Equal(t, &corev1.Probe{ProbeHandler: healthGet("/healthz"), PeriodSeconds: 5, FailureThreshold: 60}, container.StartupProbe)
			require.Equal(t, &corev1.Probe{ProbeHandler: healthGet("/healthz"), PeriodSeconds: 5}, container.LivenessProbe)
			require.Equal(t, &corev1.Probe{ProbeHandler: healthGet("/readyz")}, container.ReadinessProbe)
		})
	}
}

// TestDCGMExporterGeneratedConfigMap checks that Sync writes and deletes the generated
// exporter config only when the GPUCluster controls the ConfigMap.
func TestDCGMExporterGeneratedConfigMap(t *testing.T) {
	const namespace = "test-operator"
	stale := map[string]string{dcgmexporter.ConfigFileName: "stale"}
	key := client.ObjectKey{Namespace: namespace, Name: dcgmexporter.ConfigMapName}

	tests := map[string]struct {
		disabled       bool
		version        string
		exporterConfig string
		owned          bool
		existing       bool
		hpc            bool
		webConfig      bool
		args           []string
		env            []nvidiav1.EnvVar
		// image replaces the repository, image and version fields when set.
		image       string
		wantErr     string
		wantWarning bool
		// wantInConfig is text the generated config must contain.
		wantInConfig string
		// want is the ConfigMap left afterwards: generated, unchanged (the user's, untouched),
		// kept (the Operator's, untouched) or absent.
		want string
	}{
		"4.10 merges exporterConfig": {
			version: "4.10.0", exporterConfig: `{"observability":{"logs":{"format":"json"}}}`,
			want: "generated", wantInConfig: "format: json",
		},
		"4.10 creates it":                   {version: "4.10.0", want: "generated", wantInConfig: "schema: dcgm/v1"},
		"4.11 uses the full schema version": {version: "4.11.0", want: "generated", wantInConfig: "schema: dcgm/1.0.0"},
		// The env var overrides pod_labels.enabled, and the exporter refuses it without an allowlist.
		"4.10 with pod labels on in env writes an allowlist": {
			version: "4.10.0", env: []nvidiav1.EnvVar{{Name: dcgmexporter.PodLabelsEnvName, Value: "true"}},
			want: "generated", wantInConfig: "allow:\n      - .*",
		},
		"a digest-only image warns and still gets the config": {
			image:       "nvcr.io/nvidia/k8s/dcgm-exporter@sha256:6cb85cec88759cd5c71565db2dc9b77588ab3a43981bdc87ac5258589bdee1ed",
			wantWarning: true, want: "generated",
		},
		"no image is an error before any write": {wantErr: "dcgm-exporter image path", want: "absent"},
		"4.10 refuses a user ConfigMap":         {version: "4.10.0", existing: true, wantErr: "already exists and is not controlled", want: "unchanged"},
		"4.10 refuses a listen arg": {
			version: "4.10.0", args: []string{"-a", ":9600"}, wantErr: `remove the dcgm-exporter arg "-a"`, want: "absent",
		},
		"4.10 refuses a config file env var": {
			version: "4.10.0", env: []nvidiav1.EnvVar{{Name: dcgmexporter.ConfigFileEnvName, Value: "/custom.yaml"}},
			wantErr: "remove the dcgm-exporter env var DCGM_EXPORTER_CONFIG_FILE", want: "absent",
		},
		"4.10 refuses an HPC directory arg while HPC job mapping is on": {
			version: "4.10.0", hpc: true, args: []string{"--hpc-job-mapping-dir", "/custom/hpc"},
			wantErr: `remove the dcgm-exporter arg "--hpc-job-mapping-dir"`, want: "absent",
		},
		"4.10 refuses a web config file arg while webConfig is set": {
			version: "4.10.0", webConfig: true, args: []string{"--web-config-file", "/custom-web.yaml"},
			wantErr: `remove the dcgm-exporter arg "--web-config-file"`, want: "absent",
		},
		"4.9 refuses a listen arg": {
			version: "4.9.0", args: []string{"--address=:9600"}, wantErr: `remove the dcgm-exporter arg "--address"`, want: "absent",
		},
		"4.9 refuses an HPC directory arg while HPC job mapping is on": {
			version: "4.9.0", hpc: true, args: []string{"--hpc-job-mapping-dir", "/custom/hpc"},
			wantErr: `remove the dcgm-exporter arg "--hpc-job-mapping-dir"`, want: "absent",
		},
		"4.9 passes an HPC directory arg through while HPC job mapping is off": {
			version: "4.9.0", args: []string{"--hpc-job-mapping-dir", "/custom/hpc"}, want: "absent",
		},
		"4.9 refuses a web config": {
			version: "4.9.0", webConfig: true, wantErr: "spec.dcgmExporter.webConfig needs DCGM Exporter 4.10 or later", want: "absent",
		},
		"4.9 with a web config fails and keeps an owned one": {
			version: "4.9.0", webConfig: true, existing: true, owned: true,
			wantErr: "spec.dcgmExporter.webConfig needs DCGM Exporter 4.10 or later", want: "kept",
		},
		"4.9 passes a config file env var through": {
			version: "4.9.0", env: []nvidiav1.EnvVar{{Name: dcgmexporter.ConfigFileEnvName, Value: "/custom.yaml"}}, want: "absent",
		},
		"4.10 updates an owned one with the checked UID": {
			version: "4.10.0", existing: true, owned: true, want: "generated",
		},
		// Pods from the 4.10 template may still mount it until the rollout finishes.
		"4.9 keeps an owned one":     {version: "4.9.0", existing: true, owned: true, want: "kept"},
		"4.9 keeps a user ConfigMap": {version: "4.9.0", existing: true, want: "unchanged"},
		"4.9 with exporterConfig fails and keeps an owned one": {
			version: "4.9.0", exporterConfig: `{"observability":{"logs":{"format":"json"}}}`, existing: true, owned: true,
			wantErr: "spec.dcgmExporter.exporterConfig needs DCGM Exporter 4.10 or later", want: "kept",
		},
		"disabled deletes an owned one":   {disabled: true, existing: true, owned: true, want: "absent"},
		"disabled keeps a user ConfigMap": {disabled: true, existing: true, want: "unchanged"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{
				Enabled: new(!test.disabled), Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: test.version,
				Args: test.args, Env: test.env,
				HPCJobMapping: &nvidiav1.DCGMExporterHPCJobMappingConfig{Enabled: new(test.hpc)},
			})
			cr.UID = "gpu-cluster-uid"
			if test.exporterConfig != "" {
				cr.Spec.DCGMExporter.ExporterConfig = &apiextensionsv1.JSON{Raw: []byte(test.exporterConfig)}
			}
			if test.webConfig {
				cr.Spec.DCGMExporter.WebConfig = &nvidiav1.DCGMExporterWebConfig{Name: "exporter-tls", Key: "web.yaml"}
			}
			if test.image != "" {
				cr.Spec.DCGMExporter.Repository, cr.Spec.DCGMExporter.Image, cr.Spec.DCGMExporter.Version = "", "", ""
				t.Setenv("DCGM_EXPORTER_IMAGE", test.image)
			} else if test.version == "" && !test.disabled {
				t.Setenv("DCGM_EXPORTER_IMAGE", "")
			}

			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{
				appsv1.AddToScheme, corev1.AddToScheme, rbacv1.AddToScheme, resourcev1.AddToScheme, nvidiav1alpha1.AddToScheme, apiextensionsv1.AddToScheme,
			} {
				require.NoError(t, add(scheme))
			}
			// Turning the exporter off deletes the state's labeled objects, which needs ConfigMap in the mapper.
			mapper := meta.NewDefaultRESTMapper(nil)
			mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)
			builder := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper)
			if test.existing {
				existing := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, UID: "configmap-uid"}, Data: stale,
				}
				if test.owned {
					existing.Labels = map[string]string{consts.StateLabel: "state-dcgm-exporter"}
					existing.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: "nvidia.com/v1alpha1", Kind: "GPUCluster", Name: cr.Name, UID: cr.UID, Controller: new(true),
					}}
				}
				builder = builder.WithObjects(existing)
			}
			// The fake client ignores UIDs, so record the one that the API server would check.
			var updatedUID types.UID
			k8sClient := builder.WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if obj.GetName() == key.Name {
						updatedUID = obj.GetUID()
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
			s, err := NewStateDCGMExporter(k8sClient, namespace, scheme, dcgmExporterManifestDir)
			require.NoError(t, err)

			var logs []string
			ctx := log.IntoContext(context.Background(),
				funcr.New(func(_, args string) { logs = append(logs, args) }, funcr.Options{Verbosity: 10}))
			_, err = s.Sync(ctx, cr, draSupportedCatalog())
			warned := slices.ContainsFunc(logs, func(line string) bool {
				return strings.Contains(line, dcgmexporter.UnknownVersionMessage)
			})
			require.Equal(t, test.wantWarning, warned, "unknown-version warning")
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				// The exporter is not deployed with a config it cannot write.
				require.True(t, apierrors.IsNotFound(k8sClient.Get(context.Background(),
					client.ObjectKey{Namespace: namespace, Name: "nvidia-dcgm-exporter-dra"}, &appsv1.DaemonSet{})))
			} else {
				require.NoError(t, err)
			}

			actual := &corev1.ConfigMap{}
			err = k8sClient.Get(context.Background(), key, actual)
			switch test.want {
			case "absent":
				require.True(t, apierrors.IsNotFound(err), "ConfigMap must be absent, got %v", err)
			case "unchanged":
				require.NoError(t, err)
				require.Equal(t, stale, actual.Data)
				require.Empty(t, actual.OwnerReferences)
			case "kept":
				require.NoError(t, err)
				require.Equal(t, stale, actual.Data)
				require.True(t, metav1.IsControlledBy(actual, cr))
			case "generated":
				require.NoError(t, err)
				require.NotEqual(t, stale, actual.Data)
				require.Contains(t, actual.Data[dcgmexporter.ConfigFileName], "listen_health")
				require.Contains(t, actual.Data[dcgmexporter.ConfigFileName], test.wantInConfig)
				// The Pods would never roll to the written config if the hash came from a different one.
				ds := &appsv1.DaemonSet{}
				require.NoError(t, k8sClient.Get(context.Background(),
					client.ObjectKey{Namespace: namespace, Name: "nvidia-dcgm-exporter-dra"}, ds))
				require.Equal(t, dcgmexporter.ConfigHash([]byte(actual.Data[dcgmexporter.ConfigFileName])),
					ds.Spec.Template.Annotations[dcgmexporter.ConfigHashAnnotation])
				require.True(t, metav1.IsControlledBy(actual, cr), "the GPUCluster must control the ConfigMap")
				if test.existing {
					require.Equal(t, types.UID("configmap-uid"), updatedUID)
				}
			default:
				t.Fatalf("unknown want %q", test.want)
			}
		})
	}
}

// TestDCGMExporterHTTPSLifecycle follows one GPUCluster across image and credential changes.
func TestDCGMExporterHTTPSLifecycle(t *testing.T) {
	s, k8s := newTestDCGMExporterSyncState(t, true)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.10.0",
		WebConfig: &nvidiav1.DCGMExporterWebConfig{Name: "server", Key: "web.yaml"},
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{
			ServiceMonitorConfig: nvidiav1.ServiceMonitorConfig{Enabled: new(true)},
			Scheme:               new(promv1.SchemeHTTPS),
			BasicAuth: &promv1.BasicAuth{
				Username: corev1.SecretKeySelector{Key: "username"},
				Password: corev1.SecretKeySelector{Key: "password"},
			},
		},
	})
	cr.UID = "exporter-owner"
	spec := cr.Spec.DCGMExporter
	monitor := spec.ServiceMonitor
	key := client.ObjectKey{Namespace: "test-operator", Name: dcgmExporterServiceMonitorName}
	ctx := t.Context()
	syncLogin := func(login string) {
		t.Helper()
		monitor.BasicAuth.Username.Name = login
		monitor.BasicAuth.Password.Name = login
		_, err := s.Sync(ctx, cr, draSupportedCatalog())
		require.NoError(t, err)
	}
	check := func(login string) corev1.PodTemplateSpec {
		t.Helper()
		var sm promv1.ServiceMonitor
		require.NoError(t, k8s.Get(ctx, key, &sm))
		require.Len(t, sm.Spec.Endpoints, 1)
		ep := sm.Spec.Endpoints[0]
		require.Equal(t, "https", ep.Scheme.String())
		require.NotNil(t, ep.BasicAuth)
		require.Equal(t, login, ep.BasicAuth.Username.Name)
		require.Equal(t, login, ep.BasicAuth.Password.Name)

		var ds appsv1.DaemonSet
		require.NoError(t, k8s.Get(ctx, key, &ds))
		require.Contains(t, ds.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: "web-config", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "server"}},
		})
		return ds.Spec.Template
	}

	syncLogin("original")
	installed := check("original")
	spec.Version = "4.11.0"
	syncLogin("original")
	upgraded := check("original")
	require.NotEqual(t, installed.Spec.Containers[0].Image, upgraded.Spec.Containers[0].Image)

	// Changing only the client login must not roll the exporter.
	syncLogin("replacement")
	require.Equal(t, upgraded, check("replacement"))

	monitor.BasicAuth.Password.Name = spec.WebConfig.Name
	_, err := s.Sync(ctx, cr, draSupportedCatalog())
	require.ErrorContains(t, err, "separate Secret")
	require.Equal(t, upgraded, check("replacement"))

	// Refuse an incompatible schema before replacing the workload or its config.
	spec.ExporterConfig = &apiextensionsv1.JSON{Raw: []byte(`{"outputs":{"prometheus":{"schema":"dcgm/1.0.0"}}}`)}
	syncLogin("replacement")
	require.Equal(t, upgraded, check("replacement"))
	spec.Version = "4.10.0"
	_, err = s.Sync(ctx, cr, draSupportedCatalog())
	require.ErrorContains(t, err, "dcgm/1.0.0 requires DCGM Exporter 4.11 or later")
	require.Equal(t, upgraded, check("replacement"))
	var config corev1.ConfigMap
	require.NoError(t, k8s.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: dcgmexporter.ConfigMapName}, &config))
	require.Contains(t, config.Data[dcgmexporter.ConfigFileName], "schema: dcgm/1.0.0")

	spec.ExporterConfig = nil
	syncLogin("original")
	require.Equal(t, installed, check("original"))

	spec.Version = "4.9.0"
	_, err = s.Sync(ctx, cr, draSupportedCatalog())
	require.ErrorContains(t, err, "4.10 or later")
	require.Equal(t, installed, check("original"))
}
