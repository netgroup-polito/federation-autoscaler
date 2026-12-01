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

package catalog

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

// ErrInvalidOffer is returned when an offer cannot be stored because its key,
// TTL or validity is not valid. Use errors.Is(err, ErrInvalidOffer) to test
// for it.
var ErrInvalidOffer = errors.New("catalog: invalid offer")

// validateKey checks that providerID, siteID and serviceType are safe to embed
// in a catalog key (catalog:offer:<providerId>:<siteId>:<serviceType>) and in
// Redis SCAN and ACL patterns. All three must be DNS-1123 labels, the same rule
// Liqo applies to cluster IDs. This rejects empty IDs, ':' (key collisions) and
// Redis glob characters (* ? [ ] \).
func validateKey(providerID, siteID, serviceType string) error {
	for _, f := range []struct{ name, id string }{
		{"providerId", providerID},
		{"siteId", siteID},
		{"serviceType", serviceType},
	} {
		if errs := validation.IsDNS1123Label(f.id); len(errs) > 0 {
			return fmt.Errorf("%w: %s %q is invalid: %s",
				ErrInvalidOffer, f.name, f.id, strings.Join(errs, "; "))
		}
	}
	return nil
}

// MinTTLSeconds and MaxTTLSeconds bound Offer.TTLSeconds.
const (
	MinTTLSeconds = 60
	MaxTTLSeconds = 3600
)

// offerTTL returns how long the offer lives without a refresh: OfferTTL when
// TTLSeconds is 0, else TTLSeconds. A value outside
// [MinTTLSeconds, MaxTTLSeconds] is rejected with ErrInvalidOffer.
func offerTTL(o Offer) (time.Duration, error) {
	if o.TTLSeconds == 0 {
		return OfferTTL, nil
	}
	if o.TTLSeconds < MinTTLSeconds || o.TTLSeconds > MaxTTLSeconds {
		return 0, fmt.Errorf("%w: ttlSeconds %d is outside %d..%d",
			ErrInvalidOffer, o.TTLSeconds, MinTTLSeconds, MaxTTLSeconds)
	}
	return time.Duration(o.TTLSeconds) * time.Second, nil
}

// MaxValiditySeconds is the longest validity a provider can state: 30 days.
const MaxValiditySeconds = 2592000

// checkValidity rejects a negative or too large ValiditySeconds.
// 0 means "not stated" and is always allowed.
func checkValidity(o Offer) error {
	if o.ValiditySeconds < 0 || o.ValiditySeconds > MaxValiditySeconds {
		return fmt.Errorf("%w: validitySeconds %d is outside 0..%d",
			ErrInvalidOffer, o.ValiditySeconds, MaxValiditySeconds)
	}
	return nil
}

// checkFields checks the fields of the regional offer: the required
// bookingEndpoint, provider and serviceType, the price currency and
// billing period, and the capacity levels.
func checkFields(o Offer) error {
	if err := checkBookingEndpoint(o.BookingEndpoint); err != nil {
		return err
	}
	if strings.TrimSpace(o.Provider) == "" {
		return fmt.Errorf("%w: provider is required", ErrInvalidOffer)
	}
	if !slices.Contains(ServiceTypes, o.ServiceType) {
		return fmt.Errorf("%w: serviceType %q is not one of %v",
			ErrInvalidOffer, o.ServiceType, ServiceTypes)
	}
	if err := checkPrices(o); err != nil {
		return err
	}
	return checkCapacity(o)
}

// checkBookingEndpoint requires an https URL with a host and a port.
// An empty endpoint has no scheme, so it is rejected too.
func checkBookingEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Port() == "" {
		return fmt.Errorf("%w: bookingEndpoint %q must be https://host:port",
			ErrInvalidOffer, endpoint)
	}
	return nil
}

// currencyRE matches an ISO 4217 code: three upper-case letters.
var currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)

// checkPrices requires Currency and BillingPeriod when UnitPrices is set.
// Without prices both may be empty.
func checkPrices(o Offer) error {
	if len(o.UnitPrices) == 0 {
		return nil
	}
	if !currencyRE.MatchString(o.Currency) {
		return fmt.Errorf("%w: currency %q must be three upper-case letters",
			ErrInvalidOffer, o.Currency)
	}
	if o.BillingPeriod != BillingPeriodHour {
		return fmt.Errorf("%w: billingPeriod %q must be %q",
			ErrInvalidOffer, o.BillingPeriod, BillingPeriodHour)
	}
	return nil
}

// checkCapacity requires Available, CapacityLevels or both, and every
// level to be high, medium or low.
func checkCapacity(o Offer) error {
	if len(o.Available) == 0 && len(o.CapacityLevels) == 0 {
		return fmt.Errorf("%w: an offer needs available, capacityLevels or both",
			ErrInvalidOffer)
	}
	for res, level := range o.CapacityLevels {
		switch level {
		case CapacityHigh, CapacityMedium, CapacityLow:
		default:
			return fmt.Errorf("%w: capacityLevels[%s] %q is not high, medium or low",
				ErrInvalidOffer, res, level)
		}
	}
	return nil
}
