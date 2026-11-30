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
	corev1 "k8s.io/api/core/v1"

	"github.com/netgroup-polito/federation-autoscaler/internal/catalog"
)

// Thresholds of the free share (free / advertised) of a resource:
// over highShare is high, from lowShare to highShare is medium,
// under lowShare is low.
const (
	highShare = 0.5
	lowShare  = 0.2
)

// levelResources are the resources that get a capacity level.
// A resource the provider does not advertise (e.g. no GPUs) gets none.
var levelResources = []corev1.ResourceName{
	corev1.ResourceCPU,
	corev1.ResourceMemory,
	"nvidia.com/gpu",
}

// capacityLevel maps a free share (0 to 1) to a capacity level.
func capacityLevel(share float64) string {
	switch {
	case share > highShare:
		return catalog.CapacityHigh
	case share >= lowShare:
		return catalog.CapacityMedium
	default:
		return catalog.CapacityLow
	}
}

// capacityLevels returns a level for each of levelResources that the
// provider advertises, from its free share: free / advertised.
func capacityLevels(free, advertised corev1.ResourceList) map[corev1.ResourceName]string {
	levels := map[corev1.ResourceName]string{}
	for _, name := range levelResources {
		adv, ok := advertised[name]
		if !ok || adv.Sign() <= 0 {
			continue
		}
		f := free[name]
		levels[name] = capacityLevel(f.AsApproximateFloat64() / adv.AsApproximateFloat64())
	}
	return levels
}
