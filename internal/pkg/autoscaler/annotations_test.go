// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (internal/autoscaler), Copyright (c) 2026 Bear Binary, MIT License.

package autoscaler_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler"
)

func TestParseMachineClassAutoscaleConfig(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		annotations map[string]string
		want        *autoscaler.Config
		name        string
		wantErr     string
	}{
		{name: "not opted in", annotations: map[string]string{"other": "x"}},
		{
			name:        "defaults",
			annotations: map[string]string{autoscaler.AnnotationAutoscaleMin: "1", autoscaler.AnnotationAutoscaleMax: "5"},
			want:        &autoscaler.Config{Min: 1, Max: 5, CapacityGate: autoscaler.CapacityGateHard, MinFreeMemoryGiB: autoscaler.DefaultMinFreeMemoryGiB},
		},
		{
			name: "all fields",
			annotations: map[string]string{
				autoscaler.AnnotationAutoscaleMin:              " 0 ",
				autoscaler.AnnotationAutoscaleMax:              "3",
				autoscaler.AnnotationAutoscaleCapacityGate:     "SOFT",
				autoscaler.AnnotationAutoscaleMinFreeMemoryGiB: "0",
				autoscaler.AnnotationAutoscaleNodes:            "pve1, pve2",
			},
			want: &autoscaler.Config{Min: 0, Max: 3, CapacityGate: autoscaler.CapacityGateSoft, Nodes: []string{"pve1", "pve2"}},
		},
		{
			name:        "node group",
			annotations: map[string]string{autoscaler.AnnotationAutoscaleMin: "1", autoscaler.AnnotationAutoscaleMax: "1", autoscaler.AnnotationAutoscaleNodeGroup: "rack-a"},
			want:        &autoscaler.Config{Min: 1, Max: 1, CapacityGate: autoscaler.CapacityGateHard, MinFreeMemoryGiB: 8, NodeGroup: "rack-a"},
		},
		{name: "missing min", annotations: map[string]string{autoscaler.AnnotationAutoscaleMax: "3"}, wantErr: "autoscale-min is required"},
		{name: "missing max", annotations: map[string]string{autoscaler.AnnotationAutoscaleMin: "3"}, wantErr: "autoscale-max is required"},
		{name: "max below min", annotations: map[string]string{autoscaler.AnnotationAutoscaleMin: "3", autoscaler.AnnotationAutoscaleMax: "2"}, wantErr: "must be >="},
		{name: "negative", annotations: map[string]string{autoscaler.AnnotationAutoscaleMin: "-1", autoscaler.AnnotationAutoscaleMax: "2"}, wantErr: "must be >= 0"},
		{name: "not a number", annotations: map[string]string{autoscaler.AnnotationAutoscaleMin: "one", autoscaler.AnnotationAutoscaleMax: "2"}, wantErr: "invalid syntax"},
		{
			name:        "bad gate",
			annotations: map[string]string{autoscaler.AnnotationAutoscaleMin: "1", autoscaler.AnnotationAutoscaleMax: "2", autoscaler.AnnotationAutoscaleCapacityGate: "maybe"},
			wantErr:     "want \"hard\" or \"soft\"",
		},
		{
			name:        "bad reserve",
			annotations: map[string]string{autoscaler.AnnotationAutoscaleMin: "1", autoscaler.AnnotationAutoscaleMax: "2", autoscaler.AnnotationAutoscaleMinFreeMemoryGiB: "lots"},
			wantErr:     "min-free-memory-gib",
		},
		{
			name:        "empty node in list",
			annotations: map[string]string{autoscaler.AnnotationAutoscaleMin: "1", autoscaler.AnnotationAutoscaleMax: "2", autoscaler.AnnotationAutoscaleNodes: "pve1,,pve2"},
			wantErr:     "empty node name",
		},
		{
			name: "nodes and group",
			annotations: map[string]string{
				autoscaler.AnnotationAutoscaleMin: "1", autoscaler.AnnotationAutoscaleMax: "2",
				autoscaler.AnnotationAutoscaleNodes: "pve1", autoscaler.AnnotationAutoscaleNodeGroup: "rack-a",
			},
			wantErr: "mutually exclusive",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := autoscaler.ParseMachineClassAutoscaleConfig(tc.annotations)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
