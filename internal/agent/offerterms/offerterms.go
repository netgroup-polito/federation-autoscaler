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
	"cmp"
	"slices"
	"strconv"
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
	// Other is what the provider says beyond the fields, one text per piece.
	Other []string `json:"other,omitempty"`
}

// otherKey names the pieces of Terms.Other in a catalog offer's extras:
// "other-1", "other-2", and so on, one short text each.
const otherKey = "other-"

// Limits of the texts in an offer's extras.
const (
	maxExtras     = 20  // extras of one offer
	maxExtraRunes = 256 // characters of one extra
)

// ExtraFromOther turns the pieces into catalog extras; nil when there are none.
func ExtraFromOther(pieces []string) map[string]any {
	extra := map[string]any{}
	for _, p := range pieces {
		p = strings.TrimSpace(p)
		if p == "" || len(extra) == maxExtras {
			continue
		}
		if r := []rune(p); len(r) > maxExtraRunes {
			p = string(r[:maxExtraRunes])
		}
		extra[otherKey+strconv.Itoa(len(extra)+1)] = p
	}
	if len(extra) == 0 {
		return nil
	}
	return extra
}

// OtherFromExtra reads an offer's extras as texts: the pieces of Terms.Other
// first, in their order, then every other extra as "name=value", by name.
// Lists and nested objects are ignored.
func OtherFromExtra(extra map[string]any) []string {
	type piece struct {
		order int
		name  string
		text  string
	}
	pieces := make([]piece, 0, len(extra))
	for name, value := range extra {
		var text string
		switch v := value.(type) {
		case string:
			text = strings.TrimSpace(v)
		case bool:
			text = strconv.FormatBool(v)
		case float64:
			text = strconv.FormatFloat(v, 'f', -1, 64)
		case int:
			text = strconv.Itoa(v)
		}
		if text == "" {
			continue
		}
		p := piece{order: maxExtras + 1, name: name, text: name + "=" + text}
		if rest, ok := strings.CutPrefix(name, otherKey); ok {
			if n, err := strconv.Atoi(rest); err == nil && n >= 1 && n <= maxExtras {
				p.order, p.text = n, text
			}
		}
		pieces = append(pieces, p)
	}
	slices.SortFunc(pieces, func(a, b piece) int {
		return cmp.Or(cmp.Compare(a.order, b.order), cmp.Compare(a.name, b.name))
	})
	if len(pieces) == 0 {
		return nil
	}
	pieces = pieces[:min(len(pieces), maxExtras)]
	out := make([]string, 0, len(pieces))
	for _, p := range pieces {
		out = append(out, p.text)
	}
	return out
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
