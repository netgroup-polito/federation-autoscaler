/*
Copyright 2026 Politecnico di Torino - NetGroup.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package advertise

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/netgroup-polito/federation-autoscaler/internal/catalog"
)

func TestCapacityLevel_Thresholds(t *testing.T) {
	for _, c := range []struct {
		share float64
		want  string
	}{
		{1, catalog.CapacityHigh},
		{0.51, catalog.CapacityHigh},
		{0.5, catalog.CapacityMedium}, // exactly 50 % is not "over 50 %"
		{0.3, catalog.CapacityMedium},
		{0.2, catalog.CapacityMedium}, // exactly 20 % is still medium
		{0.19, catalog.CapacityLow},
		{0, catalog.CapacityLow},
	} {
		if got := capacityLevel(c.share); got != c.want {
			t.Errorf("capacityLevel(%v) = %q, want %q", c.share, got, c.want)
		}
	}
}

func TestCapacityLevels_BoundariesFromQuantities(t *testing.T) {
	advertised := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("10"),
		corev1.ResourceMemory: resource.MustParse("20Gi"),
		"nvidia.com/gpu":      resource.MustParse("10"),
	}
	free := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("5"),   // exactly 50 %
		corev1.ResourceMemory: resource.MustParse("4Gi"), // exactly 20 %
		"nvidia.com/gpu":      resource.MustParse("1"),   // 10 %
	}
	want := map[corev1.ResourceName]string{
		corev1.ResourceCPU:    catalog.CapacityMedium,
		corev1.ResourceMemory: catalog.CapacityMedium,
		"nvidia.com/gpu":      catalog.CapacityLow,
	}
	if got := capacityLevels(free, advertised); !reflect.DeepEqual(got, want) {
		t.Errorf("capacityLevels = %v, want %v", got, want)
	}
}

func TestCapacityLevels_ProviderWithoutGPUs(t *testing.T) {
	advertised := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("4"),
		corev1.ResourceMemory: resource.MustParse("8Gi"),
		corev1.ResourcePods:   resource.MustParse("110"), // not a levelled resource
	}
	free := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("4"),
		corev1.ResourceMemory: resource.MustParse("1Gi"),
		corev1.ResourcePods:   resource.MustParse("110"),
	}
	want := map[corev1.ResourceName]string{
		corev1.ResourceCPU:    catalog.CapacityHigh,
		corev1.ResourceMemory: catalog.CapacityLow,
	}
	if got := capacityLevels(free, advertised); !reflect.DeepEqual(got, want) {
		t.Errorf("capacityLevels = %v, want %v", got, want)
	}
}
