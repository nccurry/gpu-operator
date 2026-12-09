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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gpuv1 "github.com/NVIDIA/gpu-operator/api/nvidia/v1"
)

// TestExporterOptionExpansionLimits covers per-value and total bounds before either workload resolves.
func TestExporterOptionExpansionLimits(t *testing.T) {
	base := strings.Repeat("x", maxOptionBytes/2+1)
	repeated := make([]string, maxOptionWork/len(base)+1)
	for i := range repeated {
		repeated[i] = "$(BASE)"
	}

	for _, image := range []string{currentExporterImage, "dcgm-exporter:4.9.0"} {
		t.Run(image, func(t *testing.T) {
			for name, tc := range map[string]struct {
				args []string
				env  []gpuv1.EnvVar
				err  error
			}{
				"oversized environment expansion": {
					env: []gpuv1.EnvVar{{Name: "BASE", Value: base}, {Name: "LARGE", Value: "$(BASE)$(BASE)"}},
					err: errOptionSize,
				},
				"oversized option value": {
					args: []string{"--dump-directory", "$(BASE)$(BASE)"},
					env:  []gpuv1.EnvVar{{Name: "BASE", Value: base}},
					err:  errOptionSize,
				},
				"work after explicit terminator": {
					args: append([]string{"--"}, repeated...),
					env:  []gpuv1.EnvVar{{Name: "BASE", Value: base}},
					err:  errOptionWork,
				},
			} {
				t.Run(name, func(t *testing.T) {
					spec := &gpuv1.DCGMExporterSpec{Args: tc.args, Env: tc.env}
					resolved, err := ResolveExporterConfig(t.Context(), nil, "", image, spec, "", false)
					require.ErrorIs(t, err, tc.err)
					assert.Empty(t, resolved)
				})
			}
		})
	}

	expansion := optionExpansion{env: map[string]expandedValue{"BASE": {value: base, known: true}}}
	atLimit, err := expansion.expand("$(BASE)" + strings.Repeat("x", maxOptionBytes-len(base)))
	require.NoError(t, err)
	assert.Len(t, atLimit.value, maxOptionBytes)

	incomplete := strings.Repeat("$(", maxOptionBytes/2)
	unchanged, err := expansion.expand(incomplete)
	require.NoError(t, err)
	assert.Equal(t, expandedValue{value: incomplete, known: true}, unchanged)
}
