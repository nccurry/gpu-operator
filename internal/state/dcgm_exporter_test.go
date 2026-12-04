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
	t.Setenv("DCGM_EXPORTER_IMAGE", "nvcr.io/nvidia/k8s/dcgm-exporter:4.10.0")
	var csvMaps []client.Object
	for _, name := range []string{"custom-dcgm-exporter-metrics", "counters", "csv-one", "csv-two", "true"} {
		csvMaps = append(csvMaps, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-operator"},
			Data:       map[string]string{"dcgm-metrics.csv": "DCGM_FI_DEV_GPU_TEMP,gauge,GPU temperature"},
		})
	}
	client := fake.NewClientBuilder().
		WithRESTMapper(restMapperWithServiceMonitor(serviceMonitorCRD)).
		WithObjects(csvMaps...).
		Build()
	s, err := NewStateDCGMExporter(client, "test-operator", runtime.NewScheme(), dcgmExporterManifestDir)
	require.NoError(t, err)
	return s.(*dcgmExporterState).configurableState
}

// newDCGMExporterSyncClient prepares the API types and optional monitoring resources used during Sync.
func newDCGMExporterSyncClient(t *testing.T, serviceMonitorCRD bool, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		appsv1.AddToScheme, corev1.AddToScheme, rbacv1.AddToScheme, resourcev1.AddToScheme,
		nvidiav1alpha1.AddToScheme, promv1.AddToScheme,
	} {
		require.NoError(t, add(scheme))
	}
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(restMapperWithServiceMonitor(serviceMonitorCRD)).
		WithObjects(objects...).
		Build()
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
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.10.0"})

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
	defaults, err := dcgmexporter.DefaultDeploymentDefaults()
	require.NoError(t, err)
	assert.Equal(t, "nvcr.io/nvidia/k8s/dcgm-exporter:4.10.0", ctr.Image)
	env := envMap(ctr.Env)
	assert.Equal(t, dcgmexporter.ConfigFilePath, env[dcgmexporter.ConfigFileEnvName])
	assert.NotContains(t, env, "DCGM_EXPORTER_LISTEN")
	assert.NotContains(t, env, "DCGM_EXPORTER_COLLECTORS")
	assert.NotContains(t, env, "KUBERNETES_ENABLE_DRA")
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS")
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID")
	config := exporterConfig(t, objs)
	assert.Contains(t, config, "file: /etc/dcgm-exporter/default-counters.csv")
	assert.Contains(t, config, "mode: kubernetes")
	assert.Equal(t, config, ds.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation])
	configVolume := findVolume(t, ds, dcgmexporter.ConfigVolumeName)
	require.NotNil(t, configVolume.DownwardAPI)
	require.Len(t, configVolume.DownwardAPI.Items, 1)
	assert.Equal(t, dcgmexporter.ConfigFileName, configVolume.DownwardAPI.Items[0].Path)
	require.NotNil(t, configVolume.DownwardAPI.Items[0].FieldRef)
	assert.Equal(t, "metadata.annotations['"+dcgmexporter.ConfigAnnotation+"']", configVolume.DownwardAPI.Items[0].FieldRef.FieldPath)
	assert.Nil(t, configVolume.ConfigMap)
	// Embedded engine: no remote host-engine env.
	_, hasRemote := env["DCGM_REMOTE_HOSTENGINE_INFO"]
	assert.False(t, hasRemote, "exporter must run embedded when standalone DCGM is disabled")
	assert.NotContains(t, ds.Spec.Template.Annotations, "nvidia.com/dcgm-exporter-config-hash")
	assert.Equal(t, defaults.Ports, ctr.Ports)
	assert.Equal(t, defaults.StartupProbe, ctr.StartupProbe)
	assert.Equal(t, defaults.LivenessProbe, ctr.LivenessProbe)
	assert.Equal(t, defaults.ReadinessProbe, ctr.ReadinessProbe)
	assert.Equal(t, dcgmexporter.HealthPortName, ctr.ReadinessProbe.HTTPGet.Port.String())
	service := &corev1.Service{}
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(findByKind(objs, "Service").Object, service))
	require.Len(t, service.Spec.Ports, 1)
	assert.Equal(t, "gpu-metrics", service.Spec.Ports[0].Name)
	assert.Equal(t, int32(9400), service.Spec.Ports[0].Port)
	assert.Equal(t, intstr.FromString(dcgmexporter.MetricsPortName), service.Spec.Ports[0].TargetPort)

	require.Len(t, ctr.Resources.Claims, 1)
	assert.Equal(t, "admin-gpus", ctr.Resources.Claims[0].Name)
}

// TestDCGMExporterRolloutSettings checks that GPUCluster applies the selected strategy and
// renders a rolling-update limit as a Kubernetes count or percentage.
func TestDCGMExporterRolloutSettings(t *testing.T) {
	testCases := map[string]struct {
		strategy       string
		maxUnavailable string
		wantStrategy   appsv1.DaemonSetUpdateStrategyType
		wantLimit      *intstr.IntOrString
		wantError      bool
	}{
		"default": {
			wantStrategy: appsv1.RollingUpdateDaemonSetStrategyType,
		},
		"on delete": {
			strategy:       "OnDelete",
			maxUnavailable: "3",
			wantStrategy:   appsv1.OnDeleteDaemonSetStrategyType,
		},
		"count": {
			maxUnavailable: "3",
			wantStrategy:   appsv1.RollingUpdateDaemonSetStrategyType,
			wantLimit:      new(intstr.FromInt32(3)),
		},
		"percentage": {
			maxUnavailable: "25%",
			wantStrategy:   appsv1.RollingUpdateDaemonSetStrategyType,
			wantLimit:      new(intstr.FromString("25%")),
		},
		"full rolling update": {
			maxUnavailable: "100%",
			wantStrategy:   appsv1.RollingUpdateDaemonSetStrategyType,
			wantLimit:      new(intstr.FromString("100%")),
		},
		"zero limit": {
			maxUnavailable: "0",
			wantError:      true,
		},
		"percentage above 100": {
			maxUnavailable: "101%",
			wantError:      true,
		},
		"invalid limit": {
			maxUnavailable: "abc%",
			wantError:      true,
		},
		"signed percentage": {
			maxUnavailable: "+5%",
			wantError:      true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{})
			cr.Spec.Daemonsets.UpdateStrategy = tc.strategy
			if tc.maxUnavailable != "" {
				cr.Spec.Daemonsets.RollingUpdate = &nvidiav1.RollingUpdateSpec{MaxUnavailable: tc.maxUnavailable}
			}

			objects, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			if tc.wantError {
				require.ErrorContains(t, err, "maxUnavailable")
				return
			}
			require.NoError(t, err)

			strategy := findDaemonSet(t, objects).Spec.UpdateStrategy
			assert.Equal(t, tc.wantStrategy, strategy.Type)
			if tc.wantLimit == nil {
				assert.Nil(t, strategy.RollingUpdate)
				return
			}
			require.NotNil(t, strategy.RollingUpdate)
			assert.Equal(t, tc.wantLimit, strategy.RollingUpdate.MaxUnavailable)
		})
	}
}

// TestDCGMExporterRolloutRecovery checks strategy transitions on the persisted DaemonSet.
func TestDCGMExporterRolloutRecovery(t *testing.T) {
	ctx := context.Background()
	k8sClient := newDCGMExporterSyncClient(t, false)
	state, err := NewStateDCGMExporter(k8sClient, "test-operator", k8sClient.Scheme(), dcgmExporterManifestDir)
	require.NoError(t, err)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Repository: "nvcr.io/nvidia/k8s",
		Image:      "dcgm-exporter",
		Version:    "4.10.0",
	})
	cr.UID = "exporter-rollout"
	daemonSetKey := client.ObjectKey{Name: "nvidia-dcgm-exporter-dra", Namespace: "test-operator"}

	cr.Spec.Daemonsets.RollingUpdate = &nvidiav1.RollingUpdateSpec{MaxUnavailable: "25%"}
	_, err = state.Sync(ctx, cr, draSupportedCatalog())
	require.NoError(t, err)
	rolling := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(ctx, daemonSetKey, rolling))
	require.NotNil(t, rolling.Spec.UpdateStrategy.RollingUpdate)
	require.NotNil(t, rolling.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable)
	assert.Equal(t, intstr.FromString("25%"), *rolling.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable)

	cr.Spec.Daemonsets.UpdateStrategy = "OnDelete"
	cr.Spec.DCGMExporter.Config = &apiextensionsv1.JSON{Raw: []byte(`{"observability":{"logs":{"format":"json"}}}`)}
	_, err = state.Sync(ctx, cr, draSupportedCatalog())
	require.NoError(t, err)
	onDelete := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(ctx, daemonSetKey, onDelete))
	assert.Equal(t, appsv1.OnDeleteDaemonSetStrategyType, onDelete.Spec.UpdateStrategy.Type)
	assert.Nil(t, onDelete.Spec.UpdateStrategy.RollingUpdate)
	assert.Contains(t, onDelete.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation], "format: json")

	cr.Spec.Daemonsets.UpdateStrategy = "RollingUpdate"
	cr.Spec.Daemonsets.RollingUpdate.MaxUnavailable = "101%"
	_, err = state.Sync(ctx, cr, draSupportedCatalog())
	require.ErrorContains(t, err, "maxUnavailable")
	afterFailure := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(ctx, daemonSetKey, afterFailure))
	assert.Equal(t, onDelete.Spec, afterFailure.Spec)

	cr.Spec.Daemonsets.RollingUpdate.MaxUnavailable = "25%"
	_, err = state.Sync(ctx, cr, draSupportedCatalog())
	require.NoError(t, err)
	afterRecovery := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(ctx, daemonSetKey, afterRecovery))
	assert.Equal(t, rolling.Spec.UpdateStrategy, afterRecovery.Spec.UpdateStrategy)
	assert.Equal(t, onDelete.Spec.Template, afterRecovery.Spec.Template)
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
	assert.NotContains(t, env, "DCGM_REMOTE_HOSTENGINE_INFO")
	assert.Contains(t, exporterConfig(t, objs), "hostengine: nvidia-dcgm-dra:5555")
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
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_LABELS")
	assert.NotContains(t, env, "DCGM_EXPORTER_KUBERNETES_ENABLE_POD_UID")
	config := exporterConfig(t, objs)
	assert.Contains(t, config, "pod_uid: true")
	assert.Contains(t, config, "allow:\n      - ^app$\n      - ^team$")
}

func TestDCGMExporterCustomMetricsConfig(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Config: csvExporterConfig("true"),
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	assert.Contains(t, exporterConfig(t, objs), "file: /etc/dcgm-exporter/operator/metrics/dcgm-metrics.csv")
	mount := findVolumeMountByName(ds.Spec.Template.Spec.Containers[0].VolumeMounts, "metrics-config")
	require.NotNil(t, mount)
	assert.Equal(t, "/etc/dcgm-exporter/operator/metrics", mount.MountPath)
	assert.Empty(t, mount.SubPath)

	vol := findVolume(t, ds, "metrics-config")
	require.NotNil(t, vol.ConfigMap)
	assert.Equal(t, "true", vol.ConfigMap.Name)
	assert.Equal(t, []corev1.KeyToPath{{Key: "dcgm-metrics.csv", Path: "dcgm-metrics.csv"}}, vol.ConfigMap.Items)
	assert.Contains(t, ds.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name: "metrics-config", ReadOnly: true, MountPath: "/etc/dcgm-exporter/operator/metrics",
	}, "the ConfigMap key is projected into its parent directory without subPath")
}

// TestDCGMExporterCollectorOverrides checks that GPUCluster keeps the selected CSV when legacy options conflict.
func TestDCGMExporterCollectorOverrides(t *testing.T) {
	state := newTestDCGMExporterState(t, false)
	spec := &nvidiav1.DCGMExporterSpec{
		Config: csvExporterConfig("counters"),
		Args:   []string{"--collectors=/user/flags.csv"},
		Env:    []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_COLLECTORS", Value: "/user/env.csv"}},
	}

	objects, err := state.getManifestObjects(context.Background(), exporterCR(spec), draSupportedCatalog())
	require.NoError(t, err)

	container := findDaemonSet(t, objects).Spec.Template.Spec.Containers[0]
	assert.Empty(t, container.Args)
	assert.NotContains(t, envMap(container.Env), "DCGM_EXPORTER_COLLECTORS")
	assert.Contains(t, container.VolumeMounts, corev1.VolumeMount{
		Name: "metrics-config", ReadOnly: true, MountPath: "/etc/dcgm-exporter/operator/metrics",
	})
}

// TestDCGMExporterLegacyPinRejectsWebConfig checks that the 4.10 web Secret option is rejected
// with an older exporter image.
func TestDCGMExporterLegacyPinRejectsWebConfig(t *testing.T) {

	s := newTestDCGMExporterState(t, false)
	spec := &nvidiav1.DCGMExporterSpec{
		Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
		WebConfig: &corev1.SecretKeySelector{},
	}
	_, err := s.getManifestObjects(context.Background(), exporterCR(spec), draSupportedCatalog())
	require.ErrorContains(t, err, "require an exporter image tagged 4.10.0 or later")
}

// TestDCGMExporterConfigOverlayAndWebSecretProjection checks the ConfigMap and Secret mounts on a
// GPUCluster exporter.
func TestDCGMExporterConfigOverlayAndWebSecretProjection(t *testing.T) {
	webSelector := &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "123"},
		Key:                  "web-config.yaml",
	}
	spec := &nvidiav1.DCGMExporterSpec{
		Config:    referencedExporterConfig("exporter-config-v1", "true"),
		WebConfig: webSelector,
	}
	const labelPattern = "^example.com/exporter-color$"
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "exporter-config-v1", Namespace: "test-operator"},
		Immutable:  new(true),
		Data: map[string]string{
			"true": "sources: {kubernetes: {pod_labels: {enabled: true, allow: ['" + labelPattern + "']}}}",
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: webSelector.Name, Namespace: "test-operator"},
		Data: map[string][]byte{
			webSelector.Key: []byte("tls config"),
			"tls.crt":       []byte("certificate"),
			"tls.key":       []byte("private key"),
		},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, secret).Build()

	s := newTestDCGMExporterState(t, false)
	s.client = k8sClient

	objs, err := s.getManifestObjects(context.Background(), exporterCR(spec), draSupportedCatalog())
	require.NoError(t, err)

	daemonSet := findDaemonSet(t, objs)
	podSpec := daemonSet.Spec.Template.Spec

	configVolume := findVolume(t, daemonSet, dcgmexporter.ConfigVolumeName)
	require.NotNil(t, configVolume.DownwardAPI)
	require.Len(t, configVolume.DownwardAPI.Items, 1)
	assert.Equal(t, dcgmexporter.ConfigFileName, configVolume.DownwardAPI.Items[0].Path)
	assert.Equal(t, dcgmexporter.ConfigFilePath, envMap(podSpec.Containers[0].Env)[dcgmexporter.ConfigFileEnvName])
	config := daemonSet.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation]
	assert.Contains(t, config, labelPattern)
	assert.Contains(t, config, "web_config_file: /etc/dcgm-exporter/operator/web-config/web-config.yaml")

	require.Contains(t, podSpec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      "dcgm-exporter-config",
		MountPath: "/etc/dcgm-exporter/operator/config",
		ReadOnly:  true,
	})

	webVolume := findVolume(t, daemonSet, dcgmexporter.WebConfigVolumeName)
	require.NotNil(t, webVolume.Secret)
	assert.Equal(t, webSelector.Name, webVolume.Secret.SecretName)
	require.NotNil(t, webVolume.Secret.DefaultMode)
	assert.Equal(t, int32(0440), *webVolume.Secret.DefaultMode)
	assert.Nil(t, webVolume.Secret.Items, "all Secret keys are projected so certificate files remain available")
	require.Contains(t, podSpec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name:      dcgmexporter.WebConfigVolumeName,
		ReadOnly:  true,
		MountPath: "/etc/dcgm-exporter/operator/web-config",
	})

	assert.Equal(t, 0, kindCounts(objs)["ConfigMap"], "the Operator does not create any exporter ConfigMaps")
}

// TestDCGMExporterOverlayLoopbackRequiresHostNetworkOptIn checks that the GPUCluster exporter can
// reach a loopback host engine only with host networking.
func TestDCGMExporterOverlayLoopbackRequiresHostNetworkOptIn(t *testing.T) {
	const configYAML = "sources: {dcgm: {hostengine: localhost:5555}}"

	immutable := true
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "loopback-config", Namespace: "test-operator"},
		Immutable:  &immutable,
		Data:       map[string]string{"exporter.yaml": configYAML},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap).Build()

	s := newTestDCGMExporterState(t, false)
	s.client = k8sClient
	spec := &nvidiav1.DCGMExporterSpec{
		HostNetwork: new(false),
		Config:      referencedExporterConfig(configMap.Name, "exporter.yaml"),
	}
	cr := exporterCR(spec)
	objects, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	assert.NotContains(t, exporterConfig(t, objects), "localhost:5555")
	assert.False(t, findDaemonSet(t, objects).Spec.Template.Spec.HostNetwork)

	spec.HostNetwork = new(true)
	objects, err = s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	assert.Contains(t, exporterConfig(t, objects), "hostengine: localhost:5555")

	daemonSet := findDaemonSet(t, objects)
	assert.True(t, daemonSet.Spec.Template.Spec.HostNetwork)
	assert.Equal(t, "127.0.0.1", daemonSet.Spec.Template.Spec.Containers[0].ReadinessProbe.HTTPGet.Host)
}

// TestDCGMExporterSyncConfigRevisions checks which configuration and permissions survive an invalid update.
func TestDCGMExporterSyncConfigRevisions(t *testing.T) {
	const namespace = "test-operator"
	const configKey = "exporter.yaml"
	t.Setenv("DCGM_EXPORTER_IMAGE", "nvcr.io/nvidia/k8s/dcgm-exporter:4.10.0")
	revision := func(name, yaml string, immutable bool) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Immutable:  &immutable,
			Data:       map[string]string{configKey: yaml},
		}
	}
	k8sClient := newDCGMExporterSyncClient(t, false,
		revision("exporter-a", "sources: {kubernetes: {pod_uid: false}}", true),
		revision("exporter-b", "sources: {kubernetes: {pod_uid: true}}", true),
		revision("exporter-mutable", "sources: {kubernetes: {pod_uid: false}}", false),
	)
	s, err := NewStateDCGMExporter(k8sClient, namespace, k8sClient.Scheme(), dcgmExporterManifestDir)
	require.NoError(t, err)

	var warnings []string
	var renderLogs []string
	logger := funcr.New(func(_, message string) {
		if strings.Contains(message, "Warning: DCGM Exporter setting is deprecated") {
			warnings = append(warnings, message)
		}
		if strings.Contains(message, "Rendering objects") {
			renderLogs = append(renderLogs, message)
		}
	}, funcr.Options{Verbosity: consts.LogLevelDebug})
	ctx := log.IntoContext(t.Context(), logger)
	catalog := draSupportedCatalog()
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Config:       referencedExporterConfig("exporter-a", configKey),
		EnablePodUID: new(false),
	})
	cr.UID, cr.Generation = "exporter-owner", 1
	key := client.ObjectKey{Namespace: namespace, Name: "nvidia-dcgm-exporter-dra"}
	getDaemonSet := func() *appsv1.DaemonSet {
		ds := &appsv1.DaemonSet{}
		require.NoError(t, k8sClient.Get(ctx, key, ds))
		return ds
	}
	readRBAC := func() []client.Object {
		podReadKey := client.ObjectKey{Name: "nvidia-dcgm-exporter-dra-read-pods"}
		keys := []client.ObjectKey{key, key, podReadKey, podReadKey}
		objects := []client.Object{
			&rbacv1.Role{}, &rbacv1.RoleBinding{}, &rbacv1.ClusterRole{}, &rbacv1.ClusterRoleBinding{},
		}
		for i, obj := range objects {
			require.NoError(t, k8sClient.Get(ctx, keys[i], obj))
		}
		return objects
	}
	sync := func() {
		_, err := s.Sync(ctx, cr, catalog)
		require.NoError(t, err)
	}

	sync()
	a := getDaemonSet()
	assert.Contains(t, a.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation], "pod_uid: false")
	require.Len(t, renderLogs, 1)
	assert.Contains(t, renderLogs[0], s.Name())
	assert.NotContains(t, renderLogs[0], "pod_uid")
	sync()
	assert.Equal(t, a, getDaemonSet())
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "dcgmExporter.enablePodUID")

	cr.Generation++
	cr.Spec.DCGMExporter.Config = referencedExporterConfig("exporter-b", configKey)
	sync()
	b := getDaemonSet()
	assert.Contains(t, b.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation], "pod_uid: true")
	assert.NotEqual(t, a.Spec.Template, b.Spec.Template)
	sync()
	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[1], "dcgmExporter.enablePodUID")
	bRBAC := readRBAC()

	for _, invalid := range []struct {
		name string
		want string
	}{
		{name: "exporter-missing", want: "was not found"},
		{name: "exporter-mutable", want: "must be immutable"},
	} {
		cr.Generation++
		cr.Spec.DCGMExporter.Config = referencedExporterConfig(invalid.name, configKey)
		state, err := s.Sync(ctx, cr, catalog)
		require.ErrorContains(t, err, invalid.want)
		assert.Equal(t, SyncState(SyncStateNotReady), state)
		assert.Equal(t, b, getDaemonSet())
		assert.Equal(t, bRBAC, readRBAC())
	}

	cr.Generation++
	cr.Spec.DCGMExporter.Config = referencedExporterConfig("exporter-a", configKey)
	sync()
	assert.Equal(t, a.Spec.Template, getDaemonSet().Spec.Template)
}

func TestDCGMExporterHPCJobMapping(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		HPCJobMapping: &nvidiav1.DCGMExporterHPCJobMappingConfig{
			Enabled:   new(true),
			Directory: "/run/nvidia/dcgm-job-mapping",
		},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	assert.Contains(t, exporterConfig(t, objs), "mapping_dir: /run/nvidia/dcgm-job-mapping")
	assert.NotContains(t, envMap(ds.Spec.Template.Spec.Containers[0].Env), "DCGM_HPC_JOB_MAPPING_DIR")
	vol := findVolume(t, ds, "hpc-job-mapping")
	require.NotNil(t, vol.HostPath)
	assert.Equal(t, "/run/nvidia/dcgm-job-mapping", vol.HostPath.Path)
}

// TestDCGMExporterConfigAnnotationExcludesMetricsConfigMapSelection checks that selecting a
// different ConfigMap does not change the generated file when the mounted path is the same.
func TestDCGMExporterConfigAnnotationExcludesMetricsConfigMapSelection(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	firstCR := exporterCR(&nvidiav1.DCGMExporterSpec{
		Config: csvExporterConfig("csv-one"),
	})
	secondCR := exporterCR(&nvidiav1.DCGMExporterSpec{
		Config: csvExporterConfig("csv-two"),
	})

	firstObjects, err := s.getManifestObjects(context.Background(), firstCR, draSupportedCatalog())
	require.NoError(t, err)
	secondObjects, err := s.getManifestObjects(context.Background(), secondCR, draSupportedCatalog())
	require.NoError(t, err)
	firstDS := findDaemonSet(t, firstObjects)
	secondDS := findDaemonSet(t, secondObjects)
	assert.Equal(t,
		firstDS.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation],
		secondDS.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation],
		"changing the selected CSV ConfigMap does not change generated config YAML")
	assert.Equal(t, exporterConfig(t, firstObjects), exporterConfig(t, secondObjects))
	assert.NotEqual(t,
		findVolume(t, firstDS, "metrics-config").ConfigMap.Name,
		findVolume(t, secondDS, "metrics-config").ConfigMap.Name)
}

// TestDCGMExporterGeneratedConfigAnnotationDrivesRollout checks that changing exporter settings
// changes the Pod template.
func TestDCGMExporterGeneratedConfigAnnotationDrivesRollout(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	render := func(spec *nvidiav1.DCGMExporterSpec) string {
		objs, err := s.getManifestObjects(context.Background(), exporterCR(spec), draSupportedCatalog())
		require.NoError(t, err)
		ds := findDaemonSet(t, objs)
		return ds.Spec.Template.Annotations[dcgmexporter.ConfigAnnotation]
	}

	first := render(&nvidiav1.DCGMExporterSpec{})
	same := render(&nvidiav1.DCGMExporterSpec{})
	changed := render(&nvidiav1.DCGMExporterSpec{EnablePodLabels: new(true)})
	assert.Equal(t, first, same, "identical generated YAML keeps the Pod template stable")
	assert.NotEqual(t, first, changed, "a config change changes the Pod template annotation and triggers rollout")
}

// TestDCGMExporterDoesNotRenderCustomMetricsConfigMap checks that GPUCluster leaves the user's
// collector ConfigMap outside its managed objects.
func TestDCGMExporterDoesNotRenderCustomMetricsConfigMap(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "enabled", false: "disabled"}[enabled], func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			userConfigMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "nvidia-dcgm-exporter-config", Namespace: "test-operator", Labels: map[string]string{"owner": "user"}},
				Data:       map[string]string{"user-data": "preserve-me", "dcgm-metrics.csv": "DCGM_FI_DEV_GPU_TEMP,gauge,GPU temperature"},
			}
			s.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(userConfigMap.DeepCopy()).Build()

			spec := &nvidiav1.DCGMExporterSpec{Enabled: &enabled}
			if enabled {
				spec.Config = csvExporterConfig(userConfigMap.Name)
			}
			objs, err := s.getManifestObjects(context.Background(), exporterCR(spec), draSupportedCatalog())
			require.NoError(t, err)
			if enabled {
				assert.Equal(t, 0, kindCounts(objs)["ConfigMap"])
				ds := findDaemonSet(t, objs)
				metricsVolume := findVolume(t, ds, "metrics-config")
				require.NotNil(t, metricsVolume.ConfigMap)
				assert.Equal(t, userConfigMap.Name, metricsVolume.ConfigMap.Name)
				assert.NotNil(t, findVolume(t, ds, dcgmexporter.ConfigVolumeName).DownwardAPI)
			} else {
				assert.Empty(t, objs)
			}

			actual := &corev1.ConfigMap{}
			require.NoError(t, s.client.Get(context.Background(), types.NamespacedName{Namespace: userConfigMap.Namespace, Name: userConfigMap.Name}, actual))
			assert.Equal(t, userConfigMap.Labels, actual.Labels)
			assert.Equal(t, userConfigMap.Data, actual.Data)
		})
	}
}

// TestDCGMExporterRejectsReservedOrOversizedPodAnnotations checks that invalid Pod annotations
// fail during rendering.
func TestDCGMExporterRejectsReservedOrOversizedPodAnnotations(t *testing.T) {
	for _, test := range []struct {
		name        string
		annotations map[string]string
		want        string
	}{
		{name: "reserved generated config key", annotations: map[string]string{dcgmexporter.ConfigAnnotation: "user-value"}, want: "reserved"},
		{name: "annotation size limit", annotations: map[string]string{"user.example/config": strings.Repeat("x", 300*1024)}, want: "reduce exporter settings or other Pod annotations"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{Annotations: test.annotations})
			_, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
			require.ErrorContains(t, err, test.want)
			assert.NotContains(t, err.Error(), "version: 2")
		})
	}
}

// TestDCGMExporterKubernetesExpandedAddressUsesLiteral checks that a validated listener reaches the
// exporter after resolving its literal input.
func TestDCGMExporterKubernetesExpandedAddressUsesLiteral(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Args: []string{"--address=$(EXPORTER_LISTEN_ADDRESS)"},
		Env:  []nvidiav1.EnvVar{{Name: "EXPORTER_LISTEN_ADDRESS", Value: ":9400"}},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	assert.Equal(t, []string{"--address=:9400"}, ds.Spec.Template.Spec.Containers[0].Args)
}

// TestDCGMExporterLoopbackOverridesUseLoopbackHealthProbes checks that the probes use loopback
// when the exporter uses host networking.
func TestDCGMExporterLoopbackOverridesUseLoopbackHealthProbes(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Env: []nvidiav1.EnvVar{{Name: "DCGM_REMOTE_HOSTENGINE_INFO", Value: "localhost:5555"}},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	ds := findDaemonSet(t, objs)
	assert.True(t, ds.Spec.Template.Spec.HostNetwork)
	assert.Equal(t, corev1.DNSClusterFirstWithHostNet, ds.Spec.Template.Spec.DNSPolicy)
	assert.Equal(t, "127.0.0.1", ds.Spec.Template.Spec.Containers[0].ReadinessProbe.HTTPGet.Host)
	defaults, err := dcgmexporter.DefaultDeploymentDefaults()
	require.NoError(t, err)
	healthPort, err := defaults.Port(dcgmexporter.HealthPortName)
	require.NoError(t, err)
	assert.Contains(t, exporterConfig(t, objs), fmt.Sprintf("listen_health: 127.0.0.1:%d", healthPort))
}

// TestDCGMExporterRestoresManagedConfigOverrides checks that 4.10 settings cannot bypass the
// generated config and Service.
func TestDCGMExporterRestoresManagedConfigOverrides(t *testing.T) {
	metricsPort, err := dcgmexporter.DefaultMetricsPort()
	require.NoError(t, err)
	for _, test := range []struct {
		name string
		spec *nvidiav1.DCGMExporterSpec
	}{
		{name: "config selector env", spec: &nvidiav1.DCGMExporterSpec{Env: []nvidiav1.EnvVar{{Name: dcgmexporter.ConfigFileEnvName}}}},
		{name: "listener conflict", spec: &nvidiav1.DCGMExporterSpec{Args: []string{"--address", fmt.Sprintf("127.0.0.1:%d", metricsPort)}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newTestDCGMExporterState(t, false)
			objs, err := s.getManifestObjects(context.Background(), exporterCR(test.spec), draSupportedCatalog())
			require.NoError(t, err)
			container := findDaemonSet(t, objs).Spec.Template.Spec.Containers[0]
			assert.Empty(t, container.Args)
			assert.Equal(t, dcgmexporter.ConfigFilePath, envMap(container.Env)[dcgmexporter.ConfigFileEnvName])
			assert.Contains(t, exporterConfig(t, objs), "listen: :9400")
		})
	}
}

// exporterConfig returns the generated config from the DaemonSet template for assertions.
func exporterConfig(t *testing.T, objs []*unstructured.Unstructured) string {
	t.Helper()
	daemonSet := findByKind(objs, "DaemonSet")
	require.NotNil(t, daemonSet)
	config, found, err := unstructured.NestedString(daemonSet.Object, "spec", "template", "metadata", "annotations", dcgmexporter.ConfigAnnotation)
	require.NoError(t, err)
	require.True(t, found)
	return config
}

func TestDCGMExporterServiceMonitorSkippedWithoutCRD(t *testing.T) {
	s := newTestDCGMExporterState(t, false) // ServiceMonitor CRD not served
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{Enabled: new(true)},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	assert.Equal(t, 0, kindCounts(objs)["ServiceMonitor"],
		"ServiceMonitor must be skipped when the Prometheus Operator CRD is absent")
}

func TestDCGMExporterServiceMonitorRendered(t *testing.T) {
	s := newTestDCGMExporterState(t, true) // ServiceMonitor CRD served
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{
			Enabled:  new(true),
			Interval: "15s",
		},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	sm := findByKind(objs, "ServiceMonitor")
	require.NotNil(t, sm, "ServiceMonitor must render when the CRD is served and it is enabled")
	assert.Equal(t, "nvidia-dcgm-exporter-dra", sm.GetName())
}

// TestDCGMExporterSyncRemovesOnlyOwnedDisabledServiceMonitor keeps monitors managed by other controllers.
func TestDCGMExporterSyncRemovesOnlyOwnedDisabledServiceMonitor(t *testing.T) {
	const namespace = "test-operator"
	const name = "nvidia-dcgm-exporter-dra"
	const repository = "nvcr.io/nvidia/k8s"
	webSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "exporter-web"},
		Data: map[string][]byte{
			"web.yaml": []byte("tls_server_config: {cert_file: tls.crt, key_file: tls.key}"),
			"tls.crt":  []byte("certificate"),
			"tls.key":  []byte("private key"),
		},
	}
	k8sClient := newDCGMExporterSyncClient(t, true, webSecret)
	s, err := NewStateDCGMExporter(k8sClient, namespace, k8sClient.Scheme(), dcgmExporterManifestDir)
	require.NoError(t, err)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		Repository: repository, Image: "dcgm-exporter", Version: "4.10.0",
		WebConfig: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: webSecret.Name},
			Key:                  "web.yaml",
		},
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{
			Enabled:   new(true),
			TLSConfig: &promv1.SafeTLSConfig{},
		},
	})
	cr.UID = "exporter-owner"
	ctx := t.Context()
	catalog := draSupportedCatalog()
	sync := func() {
		_, err := s.Sync(ctx, cr, catalog)
		require.NoError(t, err)
	}
	sync()

	key := client.ObjectKey{Namespace: namespace, Name: name}
	owned := &promv1.ServiceMonitor{}
	require.NoError(t, k8sClient.Get(ctx, key, owned))
	require.True(t, metav1.IsControlledBy(owned, cr))
	require.Len(t, owned.Spec.Endpoints, 1)
	require.Equal(t, ptr.To(promv1.SchemeHTTPS), owned.Spec.Endpoints[0].Scheme)

	cr.Spec.DCGMExporter.ServiceMonitor = nil
	cr.Spec.DCGMExporter.WebConfig = nil
	cr.Spec.DCGMExporter.Config = referencedExporterConfig("missing", "exporter.yaml")
	state, err := s.Sync(ctx, cr, catalog)
	require.ErrorContains(t, err, "was not found")
	assert.Equal(t, SyncState(SyncStateNotReady), state)
	retained := &promv1.ServiceMonitor{}
	require.NoError(t, k8sClient.Get(ctx, key, retained))
	assert.Equal(t, owned, retained)

	cr.Spec.DCGMExporter.Config = nil
	cr.Spec.DCGMExporter.Version = "4.9.0"
	sync()
	require.True(t, apierrors.IsNotFound(k8sClient.Get(ctx, key, &promv1.ServiceMonitor{})))
	ds := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(ctx, key, ds))
	assert.Equal(t, repository+"/dcgm-exporter:4.9.0", ds.Spec.Template.Spec.Containers[0].Image)
	sync()

	userMonitor := &promv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace,
			Labels: map[string]string{consts.StateLabel: s.Name()},
		},
		Spec: owned.Spec,
	}
	require.NoError(t, k8sClient.Create(ctx, userMonitor))
	sync()
	require.NoError(t, k8sClient.Get(ctx, key, retained))
	assert.Equal(t, userMonitor, retained)
}

// TestDCGMExporterServiceMonitorBasicAuthUsesHTTPS checks that credentials are sent over HTTPS.
func TestDCGMExporterServiceMonitorBasicAuthUsesHTTPS(t *testing.T) {
	s := newTestDCGMExporterState(t, true)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{
			Enabled: new(true),
			BasicAuth: &promv1.BasicAuth{
				Username: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "exporter-auth"},
					Key:                  "username",
				},
				Password: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "exporter-auth"},
					Key:                  "password",
				},
			},
		},
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)
	serviceMonitor := findByKind(objs, "ServiceMonitor")
	require.NotNil(t, serviceMonitor)
	endpoints, found, err := unstructured.NestedSlice(serviceMonitor.Object, "spec", "endpoints")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, endpoints, 1)
	endpoint := endpoints[0].(map[string]any)
	assert.Equal(t, "HTTPS", endpoint["scheme"])
	assert.NotContains(t, endpoint, "tlsConfig")
	assert.Equal(t, map[string]any{
		"username": map[string]any{"name": "exporter-auth", "key": "username"},
		"password": map[string]any{"name": "exporter-auth", "key": "password"},
	}, endpoint["basicAuth"])
}

func TestDCGMExporterServiceMonitorRelabelings(t *testing.T) {
	s := newTestDCGMExporterState(t, true)
	cr := exporterCR(&nvidiav1.DCGMExporterSpec{
		ServiceMonitor: &nvidiav1.DCGMExporterServiceMonitorConfig{
			Enabled: new(true),
			TLSConfig: &promv1.SafeTLSConfig{
				CA: promv1.SecretOrConfigMap{Secret: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "prometheus-ca"},
					Key:                  "ca.crt",
				}},
				ServerName: new("dcgm-exporter.example"),
			},
			BasicAuth: &promv1.BasicAuth{
				Username: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "dcgm-exporter-auth"},
					Key:                  "username",
				},
				Password: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "dcgm-exporter-auth"},
					Key:                  "password",
				},
			},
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
	})

	objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
	require.NoError(t, err)

	sm := findByKind(objs, "ServiceMonitor")
	require.NotNil(t, sm)

	endpoints, _, err := unstructured.NestedSlice(sm.Object, "spec", "endpoints")
	require.NoError(t, err)
	require.Len(t, endpoints, 1)
	endpoint := endpoints[0].(map[string]any)

	assert.Equal(t, "HTTPS", endpoint["scheme"])
	tlsConfig, ok := endpoint["tlsConfig"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "dcgm-exporter.example", tlsConfig["serverName"])
	ca, ok := tlsConfig["ca"].(map[string]any)
	require.True(t, ok)
	secret, ok := ca["secret"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "prometheus-ca", secret["name"])
	assert.Equal(t, "ca.crt", secret["key"])
	assert.Equal(t, map[string]any{
		"username": map[string]any{"name": "dcgm-exporter-auth", "key": "username"},
		"password": map[string]any{"name": "dcgm-exporter-auth", "key": "password"},
	}, endpoint["basicAuth"])

	relabelings, ok := endpoint["relabelings"].([]any)
	require.True(t, ok, "relabelings must be rendered")
	require.Len(t, relabelings, 1)
	assert.Equal(t, "instance", relabelings[0].(map[string]any)["targetLabel"])

	metricRelabelings, ok := endpoint["metricRelabelings"].([]any)
	require.True(t, ok, "metricRelabelings must be rendered")
	require.Len(t, metricRelabelings, 1)
	assert.Equal(t, "namespace", metricRelabelings[0].(map[string]any)["targetLabel"])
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
				"prometheus.io/port": "9400",
				"prometheus.io/path": "/metrics",
			},
			expected: map[string]string{
				"prometheus.io/scrape": "true",
				"prometheus.io/port":   "9400",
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
			cr := exporterCR(&nvidiav1.DCGMExporterSpec{Annotations: tc.annotations})
			for range 2 {
				objs, err := s.getManifestObjects(context.Background(), cr, draSupportedCatalog())
				require.NoError(t, err)
				svc := findByKind(objs, "Service")
				require.NotNil(t, svc)
				assert.Equal(t, tc.expected, svc.GetAnnotations())
				podAnnotations := findDaemonSet(t, objs).Spec.Template.Annotations
				require.NotEmpty(t, podAnnotations[dcgmexporter.ConfigAnnotation])
				delete(podAnnotations, dcgmexporter.ConfigAnnotation)
				assert.Len(t, podAnnotations, len(tc.annotations))
				for key, value := range tc.annotations {
					assert.Contains(t, podAnnotations, key)
					assert.Equal(t, value, podAnnotations[key])
				}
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

// TestDCGMExporterLegacyPin checks the old health checks, collector path, and DRA settings for a
// 4.9 image.
func TestDCGMExporterLegacyPin(t *testing.T) {
	s := newTestDCGMExporterState(t, false)
	spec := &nvidiav1.DCGMExporterSpec{
		Repository: "nvcr.io/nvidia/k8s", Image: "dcgm-exporter", Version: "4.9.0",
		Config: csvExporterConfig("custom-metrics"),
		Env:    []nvidiav1.EnvVar{{Name: "DCGM_EXPORTER_CONFIG_FILE", Value: "/custom/exporter.yaml"}},
	}

	objs, err := s.getManifestObjects(context.Background(), exporterCR(spec), draSupportedCatalog())
	require.NoError(t, err)

	pod := findDaemonSet(t, objs).Spec.Template
	ctr := pod.Spec.Containers[0]

	for _, probe := range []*corev1.Probe{ctr.StartupProbe, ctr.LivenessProbe, ctr.ReadinessProbe} {
		require.Equal(t, "/health", probe.HTTPGet.Path)
		require.Equal(t, 9400, probe.HTTPGet.Port.IntValue())
	}
	require.NotContains(t, pod.Annotations, dcgmexporter.ConfigAnnotation)
	require.Contains(t, ctr.Env, corev1.EnvVar{Name: dcgmexporter.ConfigFileEnvName, Value: "/custom/exporter.yaml"})
	require.Contains(t, ctr.Env, corev1.EnvVar{Name: "DCGM_EXPORTER_COLLECTORS", Value: dcgmexporter.CustomMetricsFilePath})
	require.Contains(t, ctr.Env, corev1.EnvVar{Name: "KUBERNETES_ENABLE_DRA", Value: "true"})

	for _, volume := range pod.Spec.Volumes {
		require.NotEqual(t, dcgmexporter.ConfigVolumeName, volume.Name)
	}
}

// csvExporterConfig selects the deprecated collector ConfigMap in render tests.
func csvExporterConfig(name string) *apiextensionsv1.JSON {
	return &apiextensionsv1.JSON{Raw: fmt.Appendf(nil, `{"name":%q}`, name)}
}

// referencedExporterConfig selects an immutable config revision in render tests.
func referencedExporterConfig(name, key string) *apiextensionsv1.JSON {
	return &apiextensionsv1.JSON{Raw: fmt.Appendf(nil, `{"configMap":{"name":%q,"key":%q}}`, name, key)}
}
