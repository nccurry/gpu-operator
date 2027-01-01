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
	"strconv"

	"github.com/go-logr/logr"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// Access separates cluster-wide Pod reads from metrics ConfigMap reads.
type Access struct {
	ReadsPods      bool
	ReadsConfigMap bool
}

// APIAccess follows the container's environment order, then applies
// exporter flags. The Pod informer also serves virtual GPU attribution.
func (s Settings) APIAccess(spec *gpuv1.DCGMExporterSpec) Access {
	image, _ := gpuv1.ImagePath(spec)
	legacy := IsLegacyImage(image)
	env := s.ContainerEnv(spec, legacy, logr.Discard())

	values := ParseOverrides(env, spec.Args)
	labels, labelsSet := values[PodLabelsEnvName]
	uid, uidSet := values[PodUIDEnvName]
	if !labelsSet {
		labels = strconv.FormatBool(s.EnablePodLabels)
	}
	if !uidSet {
		uid = strconv.FormatBool(s.EnablePodUID)
	}
	virtual := values[VirtualGPUsEnvName]
	kubernetes, set := values[KubernetesEnvName]
	if !set {
		kubernetes = "true"
	}
	metrics := values[ConfigMapDataEnvName]

	file := values[ConfigFileEnvName]

	useKubernetes, _ := strconv.ParseBool(kubernetes)
	readVirtual, _ := strconv.ParseBool(virtual)
	// Before 4.11, virtual GPU attribution used only the kubelet socket.
	if readVirtual {
		older, _ := exporterBefore(image, 4, 11)
		readVirtual = !older
	}
	readLabels, _ := strconv.ParseBool(labels)
	readUID, _ := strconv.ParseBool(uid)
	// An external file can enable the other feature. Preserve an explicit
	// ClusterPolicy grant until both features are overridden. Selecting a
	// file alone never authorizes Pod reads.
	keepGrant := legacy && file != "" && (!labelsSet || !uidSet) && spec.IsKubernetesPodMetadataEnabled()
	return Access{ReadsPods: useKubernetes && (readLabels || readUID || readVirtual || keepGrant), ReadsConfigMap: metrics != "" && metrics != "none"}
}
