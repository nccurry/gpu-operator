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
	"sync"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// ConfigWarning reports a protected or deprecated exporter setting.
type ConfigWarning struct {
	Field        string
	ManagedValue any
	Replacement  string
}

// WarningLog tracks diagnostics for the current singleton revision in this process.
type WarningLog struct {
	sync.Mutex
	uid        types.UID
	generation int64
	fields     map[string]struct{}
}

// Log reports each conflicting or deprecated setting once per spec generation.
func (w *WarningLog) Log(log logr.Logger, owner metav1.Object, warnings []ConfigWarning) {
	if len(warnings) == 0 {
		return
	}

	w.Lock()
	defer w.Unlock()
	if w.fields == nil || w.uid != owner.GetUID() || w.generation != owner.GetGeneration() {
		w.uid = owner.GetUID()
		w.generation = owner.GetGeneration()
		w.fields = make(map[string]struct{})
	}

	for _, warning := range warnings {
		if _, logged := w.fields[warning.Field]; logged {
			continue
		}

		switch {
		case warning.Replacement != "" && warning.ManagedValue != nil:
			log.Info("Warning: ignoring an incompatible DCGM Exporter setting", "field", warning.Field,
				"managedValue", warning.ManagedValue, "replacement", warning.Replacement)
		case warning.Replacement != "":
			log.Info("Warning: DCGM Exporter setting is deprecated", "field", warning.Field, "replacement", warning.Replacement)
		default:
			log.Info("Warning: ignoring an incompatible DCGM Exporter setting", "field", warning.Field, "managedValue", warning.ManagedValue)
		}
		w.fields[warning.Field] = struct{}{}
	}
}

// deprecatedSettings identifies legacy fields supplied for a modern exporter.
func deprecatedSettings(spec *gpuv1.DCGMExporterSpec, csvNameSpecified bool) []ConfigWarning {
	var warnings []ConfigWarning
	for _, field := range []struct {
		name        string
		explicit    bool
		replacement string
	}{
		{"dcgmExporter.config.name", csvNameSpecified, "dcgmExporter.config.metrics"},
		{"dcgmExporter.enablePodUID", spec.EnablePodUID != nil, "dcgmExporter.config.sources.kubernetes.pod_uid"},
		{"dcgmExporter.enablePodLabels", spec.EnablePodLabels != nil, "dcgmExporter.config.sources.kubernetes.pod_labels.enabled"},
		{"dcgmExporter.podLabelAllowlistRegex", spec.PodLabelAllowlistRegex != nil, "dcgmExporter.config.sources.kubernetes.pod_labels.allow"},
	} {
		if field.explicit {
			warnings = append(warnings, ConfigWarning{Field: field.name, Replacement: field.replacement})
		}
	}
	return warnings
}
