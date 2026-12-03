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

// Package offerterms is a provider's offer terms besides prices, capacity
// and energy: the Advertise switch, the currency, the SLA level, the expected
// latency and how long a booking is guaranteed. The provider console writes
// them (ConfigMap agent-offer, key offer.yaml) and the provider agent reads
// them into its catalog offer on every cycle.
package offerterms

import (
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// Where the terms are stored.
const (
	ConfigMap = "agent-offer"
	Key       = "offer.yaml"
)

// DefaultCurrency is the prices' currency when the terms state none.
const DefaultCurrency = "EUR"

// Currencies are the currencies a provider can state.
var Currencies = []string{"EUR", "USD", "GBP"}

// SLALevels are the service levels a provider can state, best first.
var SLALevels = []string{"gold", "silver", "bronze"}

// Terms is the content of offer.yaml. Zero values mean "not stated".
type Terms struct {
	// Advertise is the switch: the offer is written to the catalog only while
	// it is on. Unset means on, so a provider without terms (M1 and M2 setups)
	// keeps advertising; a region's provider starts with it off until its
	// admin approves the offer.
	Advertise *bool `json:"advertise,omitempty"`
	// Currency of the prices, one of Currencies.
	Currency string `json:"currency,omitempty"`
	// SLA is the service level, one of SLALevels.
	SLA string `json:"sla,omitempty"`
	// ExpectedLatencyMs is the latency the provider expects (an estimate).
	ExpectedLatencyMs *float64 `json:"expectedLatencyMs,omitempty"`
	// ValiditySeconds is how long a booking is guaranteed.
	ValiditySeconds int `json:"validitySeconds,omitempty"`
}

// Parse reads offer.yaml. Empty data gives empty terms.
func Parse(data string) (Terms, error) {
	var t Terms
	if strings.TrimSpace(data) == "" {
		return t, nil
	}
	err := yaml.Unmarshal([]byte(data), &t)
	return t, err
}

// Advertising reports whether the offer is written to the catalog.
func (t Terms) Advertising() bool { return t.Advertise == nil || *t.Advertise }

// CurrencyOrDefault is the stated currency, or DefaultCurrency.
func (t Terms) CurrencyOrDefault() string {
	if slices.Contains(Currencies, t.Currency) {
		return t.Currency
	}
	return DefaultCurrency
}

// ValidSLA reports whether s is one of SLALevels.
func ValidSLA(s string) bool { return slices.Contains(SLALevels, s) }
