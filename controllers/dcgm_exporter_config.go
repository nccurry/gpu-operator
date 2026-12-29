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

package controllers

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
	"github.com/NVIDIA/gpu-operator/internal/consts"
	"github.com/NVIDIA/gpu-operator/internal/dcgmexporter"
	"github.com/NVIDIA/gpu-operator/internal/objsync"
)

// syncDCGMExporterConfigMap writes the generated config for exporters that read it. When the
// exporter is off it deletes the ConfigMap, but only if this ClusterPolicy controls it.
func syncDCGMExporterConfigMap(n ClusterPolicyController, obj *corev1.ConfigMap) (gpuv1.State, error) {
	config := &n.singleton.Spec
	if !n.isStateEnabled(n.stateNames[n.idx]) {
		return gpuv1.Disabled, dcgmexporter.DeleteOwnedConfigMap(n.ctx, n.client, obj.Namespace, n.singleton)
	}

	image, err := gpuv1.ImagePath(&config.DCGMExporter)
	if err != nil {
		return gpuv1.NotReady, err
	}
	legacy, versionKnown := dcgmexporter.ImageMode(image)
	// Check here, in both modes, so a refused setting stops the reconcile before the RBAC steps.
	settings := dcgmexporter.Resolve(&config.DCGMExporter, dcgmExporterOptions(config))
	if err := settings.CheckManaged(&config.DCGMExporter, legacy); err != nil {
		return gpuv1.NotReady, err
	}
	if legacy {
		// Fail here, before the DaemonSet state updates the exporter Pods, so a running
		// exporter keeps its current config.
		if err := dcgmexporter.CheckLegacyImageConfig(&config.DCGMExporter); err != nil {
			return gpuv1.NotReady, err
		}
		// Older exporters don't read the ConfigMap. Leave one written for 4.10 in place: until
		// the DaemonSet update rolls out, Pods may still mount it. The owner reference
		// removes it with the ClusterPolicy.
		return gpuv1.Ready, nil
	}
	if !versionKnown {
		n.logger.V(consts.LogLevelWarning).Info(dcgmexporter.UnknownVersionMessage, "image", image)
	}

	uid, err := dcgmexporter.CheckConfigMapOwner(n.ctx, n.client, obj.Namespace, n.singleton)
	if err != nil {
		return gpuv1.NotReady, err
	}
	configYAML, err := dcgmExporterConfig(config, image)
	if err != nil {
		return gpuv1.NotReady, err
	}
	// The API server rejects the update if the ConfigMap was replaced after the check. The
	// object hash includes the UID, so the first sync after the ConfigMap is created sees a
	// new hash and writes it one extra time. Later syncs leave it alone.
	obj.UID = uid
	obj.Data = map[string]string{dcgmexporter.ConfigFileName: string(configYAML)}
	return n.syncObjectState(obj, &corev1.ConfigMap{}, objsync.Options{UpToDate: objsync.ContentEqual})
}

// transformDCGMExporterConfigFile mounts the generated config and points the probes at the
// exporter's health listener.
func transformDCGMExporterConfigFile(obj *appsv1.DaemonSet, config *gpuv1.ClusterPolicySpec) error {
	podSpec := &obj.Spec.Template.Spec
	container := &podSpec.Containers[0]

	configYAML, err := dcgmExporterConfig(config, container.Image)
	if err != nil {
		return err
	}
	if obj.Spec.Template.Annotations == nil {
		obj.Spec.Template.Annotations = make(map[string]string)
	}
	// Exporter 4.10 reads the config file only at startup, so roll the Pods when it changes.
	obj.Spec.Template.Annotations[dcgmexporter.ConfigHashAnnotation] = dcgmexporter.ConfigHash(configYAML)

	podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
		Name: "generated-config",
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: dcgmexporter.ConfigMapName},
		}},
	})
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
		Name: "generated-config", ReadOnly: true, MountPath: dcgmexporter.ConfigDirectory,
	})
	if webConfig := config.DCGMExporter.WebConfig; webConfig != nil {
		// Mount the whole Secret so the web config can name cert and key files from it.
		podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
			Name: "web-config",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: webConfig.Name,
			}},
		})
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: "web-config", ReadOnly: true, MountPath: dcgmexporter.WebConfigDirectory,
		})
	}
	container.Ports = append(container.Ports, corev1.ContainerPort{
		Name: dcgmexporter.HealthPortName, ContainerPort: dcgmexporter.HealthPort,
	})
	// Keep the probe timing from the asset and change only the endpoint.
	host := ""
	if podSpec.HostNetwork {
		host = "127.0.0.1"
	}
	for _, check := range []struct {
		probe *corev1.Probe
		path  string
	}{
		{container.StartupProbe, dcgmexporter.LivenessPath},
		{container.LivenessProbe, dcgmexporter.LivenessPath},
		{container.ReadinessProbe, dcgmexporter.ReadinessPath},
	} {
		if check.probe != nil {
			check.probe.ProbeHandler = corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: check.path, Port: intstr.FromString(dcgmexporter.HealthPortName), Host: host,
			}}
		}
	}
	return nil
}

// dcgmExporterConfig renders the generated exporter config for a ClusterPolicy. The
// ConfigMap sync and the config hash annotation both call it, so they always agree.
func dcgmExporterConfig(config *gpuv1.ClusterPolicySpec, image string) ([]byte, error) {
	options := dcgmExporterOptions(config)
	options.Image = image
	return dcgmexporter.RenderConfig(&config.DCGMExporter, options)
}

// dcgmExporterOptions returns the ClusterPolicy exporter settings that don't come
// from the exporter spec.
func dcgmExporterOptions(config *gpuv1.ClusterPolicySpec) dcgmexporter.Options {
	options := dcgmexporter.Options{HostNetwork: config.DCGMExporter.IsHostNetworkEnabled()}
	if config.DCGM.IsEnabled() {
		options.RemoteHostEngine = fmt.Sprintf("nvidia-dcgm:%d", DCGMDefaultPort)
	}
	return options
}
