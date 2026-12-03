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

// Command agent is the federation-autoscaler Agent running on every consumer
// and provider cluster. Unlike the Broker and the gRPC server it does not own
// any CRDs on its local cluster: it is a pure HTTP client that polls the
// Broker every --poll-interval (default 5 s) and, when --role=consumer, also
// exposes a loopback-only REST server that the co-located gRPC server calls
// to request scale-ups / scale-downs.
//
// See docs/design.md §4.3 (Consumer Agent) and §4.4 (Provider Agent).

package main

import "testing"

func TestValidateProviderFlags(t *testing.T) {
	cases := []struct {
		name         string
		role         string
		catalogAddr  string
		providerName string
		wantErr      bool
	}{
		{"provider writing to the catalog without a name", roleProvider, "redis:6379", "", true},
		{"provider writing to the catalog with a blank name", roleProvider, "redis:6379", "   ", true},
		{"provider writing to the catalog with a name", roleProvider, "redis:6379", "Telco A", false},
		{"provider without a catalog needs no name", roleProvider, "", "", false},
		{"consumer needs no provider name", roleConsumer, "redis:6379", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateProviderFlags(tc.role, tc.catalogAddr, tc.providerName)
			if (err != nil) != tc.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestOfferLevelsOnly(t *testing.T) {
	for v, want := range map[string]bool{
		"levels": true, " levels ": true,
		"exact": false, "": false, "$(OFFER_CAPACITY)": false, "Levels": false,
	} {
		if got := offerLevelsOnly(v); got != want {
			t.Errorf("offerLevelsOnly(%q) = %v, want %v", v, got, want)
		}
	}
}
