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

package console

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	"github.com/netgroup-polito/federation-autoscaler/internal/agent/offerterms"
	"github.com/netgroup-polito/federation-autoscaler/internal/agent/ollama"
	"github.com/netgroup-polito/federation-autoscaler/internal/catalog"
)

// offerTextTimeout bounds one reading of an offer by the AI.
const offerTextTimeout = 60 * time.Second

// offerTextResponse is what POST /api/offer-text returns.
type offerTextResponse struct {
	// Understood is the reading in short, e.g. "CPU 0.02 EUR/core/h".
	Understood string `json:"understood"`
	// Settings is the reading, field by field.
	Settings ollama.OfferSettings `json:"settings"`
	// Source is "ai" (the model) or "text" (fixed patterns).
	Source string `json:"source"`
	// AIError is why the model's reading was not used, if it was not.
	AIError string `json:"aiError,omitempty"`
	// Preview is the offer as the catalog will see it: the reading over the
	// current settings. Capacity is not in it: it is written automatically.
	Preview offerPreview `json:"preview"`
	// Missing lists the required terms neither the text nor the current
	// settings give: the currency, when the offer has prices (prices
	// themselves are optional). Approve is refused while it is not empty.
	Missing []string `json:"missing,omitempty"`
	// Applied is true when the offer was approved: settings written and the
	// Advertise switch turned on.
	Applied bool `json:"applied"`
}

// offerPreview is the offer's terms as the catalog will show them.
type offerPreview struct {
	Provider          string  `json:"provider"`
	Region            string  `json:"region"`
	ServiceType       string  `json:"serviceType"`
	CPUPrice          string  `json:"cpuPrice,omitempty"`
	MemoryPrice       string  `json:"memoryPrice,omitempty"`
	GPUPrice          string  `json:"gpuPrice,omitempty"`
	Currency          string  `json:"currency,omitempty"`
	BillingPeriod     string  `json:"billingPeriod"`
	Renewable         bool    `json:"renewable"`
	CPUShare          string  `json:"cpuShare,omitempty"`
	MemoryShare       string  `json:"memoryShare,omitempty"`
	SLA               string  `json:"sla,omitempty"`
	ExpectedLatencyMs float64 `json:"expectedLatencyMs,omitempty"`
	GuaranteedHours   float64 `json:"guaranteedHours,omitempty"`
	// Other is what the offer says beyond the fields, published as written.
	Other []string `json:"other,omitempty"`
}

// missingCurrency names the required term in offerTextResponse.Missing.
const missingCurrency = "currency"

// handleOfferText reads an offer written in plain words (the AI on the
// provider, phase 1) into the provider's settings and the offer's terms, and
// previews the offer. With "apply" (Approve) it writes them, only what the
// text states, keeping the rest, and turns the Advertise switch on, so the
// next cycle writes the offer to the catalog; it is refused while a required
// term is missing. Provider-only.
func (s *Server) handleOfferText(w http.ResponseWriter, r *http.Request) {
	if s.role != RoleProvider {
		s.writeError(w, http.StatusMethodNotAllowed, "the offer text is a provider-only setting")
		return
	}
	var body struct {
		Text  string `json:"text"`
		Apply bool   `json:"apply"`
	}
	if !s.decode(w, r, &body) {
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		s.writeError(w, http.StatusBadRequest, "text is required")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), offerTextTimeout)
	defer cancel()
	res := ollama.UnderstandOffer(ctx, s.ollama, text)
	preview, missing := s.previewOffer(r.Context(), res.Settings)
	out := offerTextResponse{
		Understood: res.Settings.String(),
		Settings:   res.Settings,
		Source:     res.Source,
		AIError:    res.AIError,
		Preview:    preview,
		Missing:    missing,
	}
	if body.Apply {
		if len(missing) > 0 {
			s.writeError(w, http.StatusBadRequest, "the offer needs: "+strings.Join(missing, ", "))
			return
		}
		if err := s.applyOffer(r.Context(), res.Settings); err != nil {
			s.writeError(w, http.StatusInternalServerError, "apply the offer: "+err.Error())
			return
		}
		if err := s.setAdvertise(r.Context(), true); err != nil {
			s.writeError(w, http.StatusInternalServerError, "turn the Advertise switch on: "+err.Error())
			return
		}
		out.Applied = true
	}
	s.writeJSON(w, http.StatusOK, out)
}

// handleOfferAdvertise sets the Advertise switch: on, the offer is written to
// the catalog on every cycle; off, nothing is written and the offer expires
// within 90 s (bookings already made stay). Provider-only.
func (s *Server) handleOfferAdvertise(w http.ResponseWriter, r *http.Request) {
	if s.role != RoleProvider {
		s.writeError(w, http.StatusMethodNotAllowed, "the Advertise switch is a provider-only setting")
		return
	}
	var body struct {
		Advertise bool `json:"advertise"`
	}
	if !s.decode(w, r, &body) {
		return
	}
	if err := s.setAdvertise(r.Context(), body.Advertise); err != nil {
		s.writeError(w, http.StatusInternalServerError, "set the Advertise switch: "+err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"advertise": body.Advertise})
}

// setAdvertise writes the Advertise switch, keeping the other terms.
func (s *Server) setAdvertise(ctx context.Context, on bool) error {
	return s.mergeYAML(ctx, offerterms.ConfigMap, offerterms.Key, map[string]any{"advertise": on})
}

// readOfferTerms returns the offer's current terms (empty when unset).
func (s *Server) readOfferTerms(ctx context.Context) offerterms.Terms {
	t, err := offerterms.Parse(s.readConfigMapKey(ctx, offerterms.ConfigMap, offerterms.Key))
	if err != nil {
		s.log.V(1).Info("agent-offer unparseable", "err", err.Error())
	}
	return t
}

// previewOffer lays the reading over the current settings and lists the
// required terms still missing.
func (s *Server) previewOffer(ctx context.Context, set ollama.OfferSettings) (offerPreview, []string) {
	terms := s.readOfferTerms(ctx)
	prices := s.readPrices(ctx)
	caps := s.readCapacity(ctx)
	p := offerPreview{
		Provider:      s.readConfigMapKey(ctx, agentConfigMap, "providerName"),
		Region:        s.readConfigMapKey(ctx, agentConfigMap, "regionId"),
		ServiceType:   catalog.ServiceTypeLiqoVirtualNode,
		CPUPrice:      prices["cpu"],
		MemoryPrice:   prices["memory"],
		Currency:      terms.Currency,
		BillingPeriod: catalog.BillingPeriodHour,
		Renewable:     s.readRenewable(ctx),
		CPUShare:      caps["cpu"],
		MemoryShare:   caps["memory"],
		SLA:           terms.SLA,
		Other:         terms.Other,
	}
	if terms.ExpectedLatencyMs != nil {
		p.ExpectedLatencyMs = *terms.ExpectedLatencyMs
	}
	if terms.ValiditySeconds > 0 {
		p.GuaranteedHours = float64(terms.ValiditySeconds) / 3600
	}
	num := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	if set.CPUPrice != nil {
		p.CPUPrice = num(*set.CPUPrice)
	}
	if set.MemoryPrice != nil {
		p.MemoryPrice = num(*set.MemoryPrice)
	}
	if set.GPUPrice != nil {
		p.GPUPrice = num(*set.GPUPrice)
	}
	if set.Currency != nil {
		p.Currency = *set.Currency
	}
	if set.Renewable != nil {
		p.Renewable = *set.Renewable
	}
	if set.CPUSharePercent != nil {
		p.CPUShare = strconv.Itoa(*set.CPUSharePercent)
	}
	if set.MemorySharePercent != nil {
		p.MemoryShare = strconv.Itoa(*set.MemorySharePercent)
	}
	if set.SLA != nil {
		p.SLA = *set.SLA
	}
	if set.ExpectedLatencyMs != nil {
		p.ExpectedLatencyMs = *set.ExpectedLatencyMs
	}
	if set.GuaranteedHours != nil {
		p.GuaranteedHours = *set.GuaranteedHours
	}
	if set.Other != nil {
		p.Other = set.Other
	}

	// Prices are optional (a provider may have none, and a missing price is
	// never read as free); when there are prices, their currency is required.
	var missing []string
	hasPrice := p.CPUPrice != "" || p.MemoryPrice != "" || p.GPUPrice != ""
	if hasPrice && p.Currency == "" {
		missing = append(missing, missingCurrency)
	}
	return p, missing
}

// applyOffer writes the settings the text stated, keeping the others.
func (s *Server) applyOffer(ctx context.Context, set ollama.OfferSettings) error {
	prices := map[string]any{}
	price := func(name string, v *float64) {
		if v != nil {
			prices[name] = strconv.FormatFloat(*v, 'f', -1, 64)
		}
	}
	price("cpu", set.CPUPrice)
	price("memory", set.MemoryPrice)
	price("nvidia.com/gpu", set.GPUPrice)
	if err := s.mergeYAML(ctx, pricesConfigMap, pricesKey, prices); err != nil {
		return fmt.Errorf("write %s: %w", pricesConfigMap, err)
	}

	shares := map[string]any{}
	if set.CPUSharePercent != nil {
		shares["cpu"] = *set.CPUSharePercent
	}
	if set.MemorySharePercent != nil {
		shares["memory"] = *set.MemorySharePercent
	}
	if err := s.mergeYAML(ctx, capacityConfigMap, capacityKey, shares); err != nil {
		return fmt.Errorf("write %s: %w", capacityConfigMap, err)
	}

	if set.Renewable != nil {
		value := fmt.Sprintf("renewable: %t\n", *set.Renewable)
		if err := s.upsertConfigMap(ctx, renewableConfigMap, renewableKey, value); err != nil {
			return fmt.Errorf("write %s: %w", renewableConfigMap, err)
		}
	}

	terms := map[string]any{}
	if set.Currency != nil {
		terms["currency"] = *set.Currency
	}
	if set.SLA != nil {
		terms["sla"] = *set.SLA
	}
	if set.ExpectedLatencyMs != nil {
		terms["expectedLatencyMs"] = *set.ExpectedLatencyMs
	}
	if set.GuaranteedHours != nil {
		secs := int(math.Round(*set.GuaranteedHours * 3600))
		terms["validitySeconds"] = min(secs, catalog.MaxValiditySeconds)
	}
	// The free text always follows the approved offer: a promise the new
	// text no longer makes must not stay in the catalog.
	if set.Other != nil {
		terms["other"] = set.Other
	}
	if err := s.mergeYAML(ctx, offerterms.ConfigMap, offerterms.Key, terms); err != nil {
		return fmt.Errorf("write %s: %w", offerterms.ConfigMap, err)
	}
	return nil
}

// mergeYAML sets the given entries in the YAML map stored at data[key] of a
// ConfigMap, keeping its other entries. Nothing to set: nothing is written.
func (s *Server) mergeYAML(ctx context.Context, name, key string, entries map[string]any) error {
	if len(entries) == 0 {
		return nil
	}
	current := map[string]any{}
	var cm corev1.ConfigMap
	err := s.local.Get(ctx, types.NamespacedName{Namespace: s.ns, Name: name}, &cm)
	switch {
	case err == nil:
		if raw := strings.TrimSpace(cm.Data[key]); raw != "" {
			if err := yaml.Unmarshal([]byte(raw), &current); err != nil {
				return fmt.Errorf("read the current %s: %w", key, err)
			}
		}
	case !apierrors.IsNotFound(err):
		return err
	}
	for k, v := range entries {
		current[k] = v
	}
	data, err := yaml.Marshal(current)
	if err != nil {
		return err
	}
	return s.upsertConfigMap(ctx, name, key, string(data))
}
