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
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// TestExplicitEmptyLegacyCSVWarns verifies that an empty selector warns without creating a mount.
func TestExplicitEmptyLegacyCSVWarns(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{Config: configOptionsJSON(t, "name: ''")}

	resolved, err := ResolveExporterConfig(t.Context(), nil, "gpu-operator", "dcgm-exporter:4.10.0", spec, "", false)
	require.NoError(t, err)
	assert.Equal(t, []ConfigWarning{{Field: configField + ".name", Replacement: "dcgmExporter.config.metrics"}}, resolved.Warnings)
	assert.Empty(t, resolved.Options.MetricsConfigName)
}

// TestExporterWarningLog checks explicit deprecated values are logged once per generation.
func TestExporterWarningLog(t *testing.T) {
	spec := &gpuv1.DCGMExporterSpec{
		EnablePodUID:           new(false),
		PodLabelAllowlistRegex: []string{},
		Config:                 configOptionsJSON(t, "name: counters\nserver: {listen_health: ':9999'}"),
	}
	resolved, err := ResolveExporterConfig(
		t.Context(), exporterConfigReader(t, csvConfigMap("counters")),
		"operator", currentExporterImage, spec, "", false,
	)
	require.NoError(t, err)
	owner := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{UID: "uid", Generation: 1}}
	var entries []string
	log := funcr.New(func(_, args string) { entries = append(entries, args) }, funcr.Options{})
	var warnings WarningLog
	warnings.Log(log, owner, resolved.Warnings)
	warnings.Log(log, owner, resolved.Warnings)
	require.Len(t, entries, 4)
	for _, field := range []string{"config.server.listen_health", "config.name", "enablePodUID", "podLabelAllowlistRegex"} {
		assert.Contains(t, strings.Join(entries, "\n"), "dcgmExporter."+field)
	}
	owner.Generation++
	warnings.Log(log, owner, resolved.Warnings)
	assert.Len(t, entries, 8)
}
