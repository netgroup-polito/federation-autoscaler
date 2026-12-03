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

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	brokerv1alpha1 "github.com/netgroup-polito/federation-autoscaler/api/broker/v1alpha1"
	"github.com/netgroup-polito/federation-autoscaler/internal/broker/chunk"
	"github.com/netgroup-polito/federation-autoscaler/internal/broker/sites"
)

// defaultReservationTimeout is the fallback deadline stamped on a new
// Reservation's Status.ExpiresAt when ServerOptions.ReservationTimeout
// is unset. A non-renewed reservation past this deadline is moved to
// Expired by the reconciler.
//
// IMPORTANT: v1 has NO renewal mechanism — the deadline is fixed at
// creation and the consumer heartbeat does not extend it. So this must
// outlast any workload that legitimately holds borrowed capacity, NOT
// merely the time-to-Peered. The original 15-min value (chosen only to
// cover the 3-5 min `liqoctl peer` window) force-expired ACTIVE
// reservations — Cluster-Autoscaler-driven scale-down never got to run
// because expiry reached the terminal phase first. 24h is a safe
// non-renewing default; tune via --reservation-timeout. Proper renewal
// is tracked as future work (see docs/design.md / memory).
const defaultReservationTimeout = 24 * time.Hour

// nodeGroupID returns the canonical node-group identifier the Broker
// surfaces to consumers (`ng-<provider>-<chunkType>`). Used to validate the
// `nodeGroupId` field clients send in the reservation request body.
func nodeGroupID(providerClusterID string, chunkType brokerv1alpha1.ChunkType) string {
	return fmt.Sprintf("ng-%s-%s", providerClusterID, strings.ToLower(string(chunkType)))
}

// -----------------------------------------------------------------------------
// 7.3.5 — POST /api/v1/reservations   (Consumer Agent → Broker, synchronous)
// -----------------------------------------------------------------------------

func (s *Server) handleReservationCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	requestID := r.Header.Get(HeaderRequestID)
	consumerID := ClusterIDFromContext(ctx)

	var req ReservationRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, ErrorResponse{
			Code: ErrCodeInvalidRequest, Message: err.Error(), RequestID: requestID,
		})
		return
	}
	if err := validateReservationRequest(&req); err != nil {
		writeError(w, http.StatusBadRequest, ErrorResponse{
			Code: ErrCodeInvalidRequest, Message: err.Error(), RequestID: requestID,
		})
		return
	}

	// Consumer must have heartbeated at least once so we know its Liqo
	// cluster ID. 412 is the canonical "missing prerequisite" status.
	consumerEntry, ok := s.consumers.Lookup(consumerID)
	if !ok {
		writeError(w, http.StatusPreconditionFailed, ErrorResponse{
			Code:      ErrCodeServiceUnavailable,
			Message:   "no heartbeat received for this consumer; send POST /api/v1/heartbeat first",
			RequestID: requestID,
		})
		return
	}

	// Resolve the matching ClusterAdvertisement (chunkType + Available check).
	// The chunk-count availability check happens later, atomically with the
	// reservation itself, via reserveChunks — see its doc comment for why a
	// plain read-then-check here would race under concurrent requests.
	cadv, errResp, status := s.findAdvertisement(ctx, req.ProviderClusterID, req.ChunkType)
	if errResp != nil {
		errResp.RequestID = requestID
		writeError(w, status, *errResp)
		return
	}
	if req.IsAmount() {
		req.ChunkType = cadv.Spec.ClusterType
	}

	// Idempotency key from header. Clients SHOULD send it; if they don't,
	// the Broker mints one and the call becomes effectively non-idempotent.
	resName, err := reservationName(r.Header.Get(HeaderReservationID))
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrorResponse{
			Code: ErrCodeInvalidRequest, Message: err.Error(), RequestID: requestID,
		})
		return
	}

	// Idempotent hit: if a Reservation with this name exists, return its
	// current state. Treat a Spec mismatch as 409 Conflict — same key MUST
	// imply the same payload, otherwise it is a client bug.
	existing := &brokerv1alpha1.Reservation{}
	switch err := s.client.Get(ctx, types.NamespacedName{Name: resName, Namespace: s.namespace}, existing); {
	case err == nil:
		if !sameReservationRequest(&existing.Spec, &req, consumerID, consumerEntry.LiqoClusterID, cadv.Spec.LiqoClusterID) {
			writeError(w, http.StatusConflict, ErrorResponse{
				Code: ErrCodeConflict,
				Message: fmt.Sprintf("reservation %q already exists with a different spec",
					resName),
				RequestID: requestID,
			})
			return
		}
		writeJSON(w, http.StatusOK, s.bookingAnswer(existing))
		return
	case !apierrors.IsNotFound(err):
		s.log.Error(err, "get Reservation failed", "name", resName, "requestId", requestID)
		writeError(w, http.StatusInternalServerError, ErrorResponse{
			Code: ErrCodeInternalError, Message: "reservation read failed",
			RequestID: requestID,
		})
		return
	}

	// A NEW booking made on an expired offer is refused (a retry of an existing
	// one was answered above): the consumer should read the catalog again.
	if req.OfferExpiresAt != nil && !time.Now().Before(req.OfferExpiresAt.Time) {
		writeError(w, http.StatusConflict, ErrorResponse{
			Code: ErrCodeOfferExpired,
			Message: fmt.Sprintf("the offer of provider %q this booking was made on expired at %s",
				req.ProviderClusterID, req.OfferExpiresAt.UTC().Format(time.RFC3339)),
			RequestID: requestID,
		})
		return
	}

	// Region orchestrator: the whole booking must fit in one edge site. The
	// pick and the create run under one lock so two bookings never count the
	// same free room; the site is stored on the Reservation and never returned.
	var choice sites.Choice
	if s.sites != nil {
		s.siteMu.Lock()
		defer s.siteMu.Unlock()
		want := req.Resources
		if !req.IsAmount() {
			want = s.perChunkResources(cadv)
		}
		consumer := sites.Consumer{NetworkNode: req.ConsumerNetworkNode, MaxRTTMs: req.MaxLatencyMs}
		if loc := req.ConsumerLocation; loc != nil {
			consumer.Latitude, consumer.Longitude, consumer.HasLocation = loc.Latitude, loc.Longitude, true
		}
		var reason sites.Reason
		choice, reason, err = s.sites.Pick(ctx, want, consumer)
		if err != nil {
			s.log.Error(err, "edge site pick failed", "requestId", requestID)
			writeError(w, http.StatusInternalServerError, ErrorResponse{
				Code: ErrCodeInternalError, Message: "edge site lookup failed", RequestID: requestID,
			})
			return
		}
		switch reason {
		case sites.NoRoom:
			writeError(w, http.StatusConflict, ErrorResponse{
				Code: ErrCodeInsufficientCapacity,
				Message: fmt.Sprintf("no edge site of provider %q can hold %s",
					req.ProviderClusterID, chunk.Format(want)),
				RequestID: requestID,
			})
			return
		case sites.TooFar:
			writeError(w, http.StatusConflict, ErrorResponse{
				Code: ErrCodeLatencyLimitNotMet,
				Message: fmt.Sprintf("no edge site of provider %q with room for %s is within %v ms",
					req.ProviderClusterID, chunk.Format(want), req.MaxLatencyMs),
				RequestID: requestID,
			})
			return
		}
	}

	// Atomically check-and-reserve the requested chunks, or the requested
	// amount. Must happen before creating the Reservation object: this is the
	// sole capacity gate (see reserveChunks's doc comment for why it replaced a
	// plain read followed by a later, separate increment).
	if req.IsAmount() {
		ok, free, err := s.reserveAmount(ctx, cadv.Name, req.Resources)
		if err != nil {
			s.log.Error(err, "reserve amount failed", "clusterId", cadv.Name, "requestId", requestID)
			writeError(w, http.StatusInternalServerError, ErrorResponse{
				Code: ErrCodeInternalError, Message: "reservation capacity update failed",
				RequestID: requestID,
			})
			return
		}
		if !ok {
			writeError(w, http.StatusConflict, ErrorResponse{
				Code: ErrCodeInsufficientCapacity,
				Message: fmt.Sprintf("provider %q has %s free; %s requested",
					req.ProviderClusterID, chunk.Format(free), chunk.Format(req.Resources)),
				Details: map[string]any{
					"available": free,
					"requested": req.Resources,
				},
				RequestID: requestID,
			})
			return
		}
	} else {
		reserved, available, err := s.reserveChunks(ctx, cadv.Name, req.ChunkCount)
		if err != nil {
			s.log.Error(err, "reserve chunks failed", "clusterId", cadv.Name, "requestId", requestID)
			writeError(w, http.StatusInternalServerError, ErrorResponse{
				Code: ErrCodeInternalError, Message: "reservation capacity update failed",
				RequestID: requestID,
			})
			return
		}
		if !reserved {
			writeError(w, http.StatusConflict, ErrorResponse{
				Code: ErrCodeInsufficientCapacity,
				Message: fmt.Sprintf("provider %q has %d chunks available; %d requested",
					req.ProviderClusterID, available, req.ChunkCount),
				Details: map[string]any{
					"available": available,
					"requested": req.ChunkCount,
				},
				RequestID: requestID,
			})
			return
		}
	}

	// Re-run the sizer over the provider's advertised capacity to recover
	// per-chunk resources. The CRD's spec.resources field is +required,
	// so we cannot leave it nil — it is also exactly the value Cluster
	// Autoscaler needs to build node templates.
	perChunk := s.perChunkResources(cadv)
	if req.IsAmount() {
		perChunk = req.Resources
	}

	resv := buildReservation(resName, s.namespace, &req, consumerID,
		consumerEntry.LiqoClusterID, cadv.Spec.LiqoClusterID, perChunk)
	resv.Spec.Site = choice.Site
	resv.Spec.SiteLatencyMs = choice.RTTMs
	resv.Spec.SiteLatencySource = choice.LatencySource
	if err := s.client.Create(ctx, resv); err != nil {
		s.log.Error(err, "create Reservation failed", "name", resName, "requestId", requestID)
		// Roll back the chunks we just reserved — otherwise they stay marked
		// reserved with no Reservation object behind them, permanently
		// shrinking this provider's real availability.
		if rbErr := s.giveBack(ctx, cadv.Name, &resv.Spec); rbErr != nil {
			s.log.Error(rbErr, "rollback reserved capacity after failed create also failed",
				"clusterId", cadv.Name, "requestId", requestID)
		}
		writeError(w, http.StatusInternalServerError, ErrorResponse{
			Code: ErrCodeInternalError, Message: "reservation persistence failed",
			RequestID: requestID,
		})
		return
	}

	// Stamp initial status so the client sees Pending, not the empty zero
	// value. Best-effort: a failed Status().Update is just a delayed log.
	if err := s.initReservationStatus(ctx, resv); err != nil {
		s.log.Info("initial Reservation status update failed",
			"err", err.Error(), "name", resName, "requestId", requestID)
	}

	if choice.Site != "" {
		s.log.Info("booking placed on an edge site", "name", resName, "consumer", consumerID,
			"site", choice.Site, "rttMs", choice.RTTMs, "latencySource", choice.LatencySource,
			"consumerNetworkNode", req.ConsumerNetworkNode, "requestId", requestID)
	}
	writeJSON(w, http.StatusCreated, s.bookingAnswer(resv))
}

// validateReservationRequest enforces the wire-level invariants the CRD
// validators would also catch. Surfaced as 400s so misuse is visible
// without an etcd round trip.
func validateReservationRequest(req *ReservationRequest) error {
	if err := validateLatencyLimit(req); err != nil {
		return err
	}
	if req.IsAmount() {
		return validateAmountRequest(req)
	}
	switch {
	case req.ProviderClusterID == "":
		return errors.New("providerClusterId is required")
	case req.ChunkCount < 1:
		return errors.New("chunkCount must be >= 1")
	case req.ChunkCount > 1:
		// A Reservation materialises exactly one Liqo ResourceSlice, hence one
		// borrowed node. Accepting N here would deduct N chunks and report N to
		// Cluster Autoscaler while delivering one node. Callers ask for N nodes
		// by making N reservations (see NodeGroupIncreaseSize).
		return fmt.Errorf("chunkCount must be 1 (one reservation = one chunk = one node); "+
			"request %d separate reservations instead, got %d", req.ChunkCount, req.ChunkCount)
	case req.ChunkType == "":
		return errors.New("chunkType is required")
	}
	if req.ChunkType != brokerv1alpha1.ChunkTypeStandard && req.ChunkType != brokerv1alpha1.ChunkTypeGPU {
		return fmt.Errorf("unknown chunkType %q", req.ChunkType)
	}
	if req.NodeGroupID != "" {
		want := nodeGroupID(req.ProviderClusterID, req.ChunkType)
		if req.NodeGroupID != want {
			return fmt.Errorf("nodeGroupId %q does not match (provider, chunkType) — want %q",
				req.NodeGroupID, want)
		}
	}
	return nil
}

// validateLatencyLimit checks MaxLatencyMs, ConsumerLocation and DurationSeconds.
func validateLatencyLimit(req *ReservationRequest) error {
	switch {
	case req.MaxLatencyMs < 0:
		return fmt.Errorf("maxLatencyMs must be >= 0, got %v", req.MaxLatencyMs)
	case req.MaxLatencyMs > 0 && req.ConsumerLocation == nil && req.ConsumerNetworkNode == "":
		return errors.New("consumerNetworkNode or consumerLocation is required with maxLatencyMs")
	case req.DurationSeconds < 0:
		return fmt.Errorf("durationSeconds must be >= 0, got %d", req.DurationSeconds)
	}
	if loc := req.ConsumerLocation; loc != nil {
		if loc.Latitude < -90 || loc.Latitude > 90 || loc.Longitude < -180 || loc.Longitude > 180 {
			return fmt.Errorf("consumerLocation out of range: %v, %v", loc.Latitude, loc.Longitude)
		}
	}
	return nil
}

// validateAmountRequest checks an Amount request and normalises ChunkCount to
// 1: an amount is always one virtual node.
func validateAmountRequest(req *ReservationRequest) error {
	switch {
	case req.ProviderClusterID == "":
		return errors.New("providerClusterId is required")
	case req.ChunkCount < 0 || req.ChunkCount > 1:
		return fmt.Errorf("chunkCount must be 0 or 1 with resources (an amount is one node), got %d", req.ChunkCount)
	case req.NodeGroupID != "":
		return errors.New("nodeGroupId must be empty with resources: an amount is not part of a node group")
	}
	if req.ChunkType != "" && req.ChunkType != brokerv1alpha1.ChunkTypeStandard && req.ChunkType != brokerv1alpha1.ChunkTypeGPU {
		return fmt.Errorf("unknown chunkType %q", req.ChunkType)
	}
	if err := chunk.ValidateAmount(req.Resources); err != nil {
		return err
	}
	req.ChunkCount = 1
	return nil
}

// reservationName returns either the X-Reservation-Id header value (when
// it is a valid DNS-1123 subdomain) or `res-<uuid>` if the header is empty.
func reservationName(header string) (string, error) {
	if header == "" {
		return "res-" + uuid.NewString(), nil
	}
	if errs := validation.IsDNS1123Subdomain(header); len(errs) > 0 {
		return "", fmt.Errorf("X-Reservation-Id %q is not a valid DNS-1123 subdomain: %s",
			header, strings.Join(errs, "; "))
	}
	return header, nil
}

// findAdvertisement picks the ClusterAdvertisement matching a reservation
// request. Returns (nil, *ErrorResponse, status) on a recoverable failure.
func (s *Server) findAdvertisement(
	ctx context.Context, providerClusterID string, chunkType brokerv1alpha1.ChunkType,
) (*brokerv1alpha1.ClusterAdvertisement, *ErrorResponse, int) {
	cadv := &brokerv1alpha1.ClusterAdvertisement{}
	err := s.client.Get(ctx, types.NamespacedName{Name: providerClusterID, Namespace: s.namespace}, cadv)
	if apierrors.IsNotFound(err) {
		return nil, &ErrorResponse{
			Code:    ErrCodeNotFound,
			Message: fmt.Sprintf("no advertisement for provider %q", providerClusterID),
		}, http.StatusNotFound
	}
	if err != nil {
		s.log.Error(err, "get ClusterAdvertisement failed", "clusterId", providerClusterID)
		return nil, &ErrorResponse{
			Code:    ErrCodeInternalError,
			Message: "advertisement read failed",
		}, http.StatusInternalServerError
	}
	if chunkType != "" && cadv.Spec.ClusterType != chunkType {
		return nil, &ErrorResponse{
			Code: ErrCodeNotFound,
			Message: fmt.Sprintf("provider %q advertises chunkType %q, requested %q",
				providerClusterID, cadv.Spec.ClusterType, chunkType),
		}, http.StatusNotFound
	}
	if !cadv.Status.Available {
		return nil, &ErrorResponse{
			Code:    ErrCodeServiceUnavailable,
			Message: fmt.Sprintf("provider %q is not currently Available", providerClusterID),
		}, http.StatusServiceUnavailable
	}
	return cadv, nil, http.StatusOK
}

// buildReservation hydrates the CR object from the request. Spec is
// considered immutable from this point forward; the Reservation reconciler
// drives status transitions.
func buildReservation(
	name, namespace string, req *ReservationRequest,
	consumerID, consumerLiqoID, providerLiqoID string,
	perChunk corev1.ResourceList,
) *brokerv1alpha1.Reservation {
	return &brokerv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: brokerv1alpha1.ReservationSpec{
			ConsumerClusterID:     consumerID,
			ConsumerLiqoClusterID: consumerLiqoID,
			ProviderClusterID:     req.ProviderClusterID,
			ProviderLiqoClusterID: providerLiqoID,
			ChunkCount:            req.ChunkCount,
			ChunkType:             req.ChunkType,
			Resources:             perChunk,
			Amount:                req.IsAmount(),
			DurationSeconds:       req.DurationSeconds,
			Namespaces:            req.Namespaces,
		},
	}
}

// perChunkResources returns the per-chunk capacity matching cadv's
// advertised resources, by re-running the configured sizer. Used by the
// reservation handler to populate the +required Reservation.spec.resources
// field. Returns an empty list if the sizer produced nothing — callers
// should validate against zero before calling Create on the CR.
func (s *Server) perChunkResources(cadv *brokerv1alpha1.ClusterAdvertisement) corev1.ResourceList {
	return perChunkResourcesWith(s.sizer, cadv)
}

// reserveAmount atomically checks and reserves an amount against the named
// ClusterAdvertisement, retrying on optimistic-concurrency conflicts like
// reserveChunks. ok=false returns what was free when the check committed.
func (s *Server) reserveAmount(
	ctx context.Context, clusterID string, amount corev1.ResourceList,
) (ok bool, free corev1.ResourceList, err error) {
	for attempt := 0; attempt < 3; attempt++ {
		cadv := &brokerv1alpha1.ClusterAdvertisement{}
		if err := s.client.Get(ctx, types.NamespacedName{Name: clusterID, Namespace: s.namespace}, cadv); err != nil {
			return false, nil, err
		}
		free := chunk.FreeForAmount(s.sizer, cadv)
		if !chunk.Fits(free, amount) {
			return false, free, nil
		}
		chunk.ApplyAmount(s.sizer, cadv, amount, +1)
		if err := s.client.Status().Update(ctx, cadv); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return false, nil, err
		}
		return true, nil, nil
	}
	return false, nil, errors.New("exhausted conflict retries reserving an amount")
}

// adjustReservedAmount removes amount from the provider's ReservedResources
// (release or rollback), recomputing TotalChunks and AvailableChunks.
// Conflict-retry up to 3 times like adjustReservedChunks.
func (s *Server) adjustReservedAmount(ctx context.Context, clusterID string, amount corev1.ResourceList) error {
	for attempt := 0; attempt < 3; attempt++ {
		cadv := &brokerv1alpha1.ClusterAdvertisement{}
		if err := s.client.Get(ctx, types.NamespacedName{Name: clusterID, Namespace: s.namespace}, cadv); err != nil {
			return err
		}
		chunk.ApplyAmount(s.sizer, cadv, amount, -1)
		if err := s.client.Status().Update(ctx, cadv); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		return nil
	}
	return errors.New("exhausted conflict retries releasing an amount")
}

// giveBack returns a reservation's capacity to its provider: its amount for an
// Amount reservation, its chunks otherwise.
func (s *Server) giveBack(ctx context.Context, clusterID string, spec *brokerv1alpha1.ReservationSpec) error {
	if spec.Amount {
		return s.adjustReservedAmount(ctx, clusterID, spec.Resources)
	}
	return s.adjustReservedChunks(ctx, clusterID, -spec.ChunkCount)
}

// initReservationStatus stamps Phase=Pending plus CreatedAt/ExpiresAt so
// the response body has a deterministic shape from request #1 onwards.
func (s *Server) initReservationStatus(ctx context.Context, resv *brokerv1alpha1.Reservation) error {
	now := metav1.Now()
	resv.Status = brokerv1alpha1.ReservationStatus{
		ObservedGeneration: resv.Generation,
		Phase:              brokerv1alpha1.ReservationPhasePending,
		CreatedAt:          &now,
		ExpiresAt:          brokerv1alpha1.ExpiryOf(now.Time, &resv.Spec, s.reservationTimeout),
	}
	return s.client.Status().Update(ctx, resv)
}

// adjustReservedChunks updates the ClusterAdvertisement's status fields by
// `delta` (positive on reservation, negative on release). Conflict-retry
// up to 3 times to ride out concurrent reconciler updates.
func (s *Server) adjustReservedChunks(ctx context.Context, clusterID string, delta int32) error {
	for attempt := 0; attempt < 3; attempt++ {
		cadv := &brokerv1alpha1.ClusterAdvertisement{}
		if err := s.client.Get(ctx, types.NamespacedName{Name: clusterID, Namespace: s.namespace}, cadv); err != nil {
			return err
		}
		next := cadv.Status.ReservedChunks + delta
		if next < 0 {
			next = 0
		}
		cadv.Status.ReservedChunks = next
		avail := cadv.Status.TotalChunks - next
		if avail < 0 {
			avail = 0
		}
		cadv.Status.AvailableChunks = avail
		if err := s.client.Status().Update(ctx, cadv); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		return nil
	}
	return errors.New("exhausted conflict retries updating ClusterAdvertisement status")
}

// reserveChunks atomically checks and reserves `count` chunks against the
// named ClusterAdvertisement, retrying on optimistic-concurrency conflicts
// so the availability check and the increment always happen against the
// SAME read — closing the race where two concurrent requests could both
// see "capacity available" before either commits its increment, admitting
// more reservations than the provider actually has room for (observed at
// low chunk counts: current_reserved ending up above max_size).
//
// ok=false, available=N means insufficient capacity (N chunks were free at
// the moment the check actually committed against the API server) — the
// caller should reject with 409 and create nothing. A non-nil err is an
// infrastructure failure (distinct from "insufficient capacity").
func (s *Server) reserveChunks(ctx context.Context, clusterID string, count int32) (ok bool, available int32, err error) {
	for attempt := 0; attempt < 3; attempt++ {
		cadv := &brokerv1alpha1.ClusterAdvertisement{}
		if err := s.client.Get(ctx, types.NamespacedName{Name: clusterID, Namespace: s.namespace}, cadv); err != nil {
			return false, 0, err
		}
		if cadv.Status.AvailableChunks < count {
			return false, cadv.Status.AvailableChunks, nil
		}
		next := cadv.Status.ReservedChunks + count
		cadv.Status.ReservedChunks = next
		avail := cadv.Status.TotalChunks - next
		if avail < 0 {
			avail = 0
		}
		cadv.Status.AvailableChunks = avail
		if err := s.client.Status().Update(ctx, cadv); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return false, 0, err
		}
		return true, avail, nil
	}
	return false, 0, errors.New("exhausted conflict retries reserving chunks")
}

// sameReservationRequest reports whether an existing Reservation matches a
// fresh request — used by the X-Reservation-Id idempotency path.
func sameReservationRequest(
	spec *brokerv1alpha1.ReservationSpec, req *ReservationRequest,
	consumerID, consumerLiqoID, providerLiqoID string,
) bool {
	if spec.ConsumerClusterID != consumerID ||
		spec.ConsumerLiqoClusterID != consumerLiqoID ||
		spec.ProviderClusterID != req.ProviderClusterID ||
		spec.ProviderLiqoClusterID != providerLiqoID ||
		spec.ChunkCount != req.ChunkCount ||
		spec.ChunkType != req.ChunkType ||
		spec.Amount != req.IsAmount() ||
		spec.DurationSeconds != req.DurationSeconds {
		return false
	}
	if spec.Amount && !sameResources(spec.Resources, req.Resources) {
		return false
	}
	if len(spec.Namespaces) != len(req.Namespaces) {
		return false
	}
	for i := range spec.Namespaces {
		if spec.Namespaces[i] != req.Namespaces[i] {
			return false
		}
	}
	return true
}

// sameResources reports whether two resource lists hold the same quantities.
func sameResources(a, b corev1.ResourceList) bool {
	if len(a) != len(b) {
		return false
	}
	for name, qa := range a {
		qb, ok := b[name]
		if !ok || qa.Cmp(qb) != 0 {
			return false
		}
	}
	return true
}

// -----------------------------------------------------------------------------
// 7.3.8 — GET /api/v1/reservations/{id}   (both agents)
// -----------------------------------------------------------------------------

func (s *Server) handleReservationGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	requestID := r.Header.Get(HeaderRequestID)
	resName := r.PathValue("id")
	callerID := ClusterIDFromContext(ctx)

	if resName == "" {
		writeError(w, http.StatusBadRequest, ErrorResponse{
			Code: ErrCodeInvalidRequest, Message: "id is required", RequestID: requestID,
		})
		return
	}

	resv := &brokerv1alpha1.Reservation{}
	if err := s.client.Get(ctx, types.NamespacedName{Name: resName, Namespace: s.namespace}, resv); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusNotFound, ErrorResponse{
				Code:      ErrCodeNotFound,
				Message:   fmt.Sprintf("reservation %q not found", resName),
				RequestID: requestID,
			})
			return
		}
		s.log.Error(err, "get Reservation failed", "name", resName, "requestId", requestID)
		writeError(w, http.StatusInternalServerError, ErrorResponse{
			Code: ErrCodeInternalError, Message: "reservation read failed",
			RequestID: requestID,
		})
		return
	}

	if !isReservationParticipant(callerID, resv) {
		writeError(w, http.StatusForbidden, ErrorResponse{
			Code:      ErrCodeForbidden,
			Message:   "caller is neither the consumer nor the provider of this reservation",
			RequestID: requestID,
		})
		return
	}

	writeJSON(w, http.StatusOK, s.bookingAnswer(resv))
}

func isReservationParticipant(clusterID string, resv *brokerv1alpha1.Reservation) bool {
	return clusterID == resv.Spec.ConsumerClusterID || clusterID == resv.Spec.ProviderClusterID
}

// -----------------------------------------------------------------------------
// 7.3.10 — GET /api/v1/reservations   (Consumer Agent)
// -----------------------------------------------------------------------------

// handleReservationList returns every reservation the caller holds as the
// consumer, in any phase, sorted by ID. A consumer-side brain uses it to know
// its own in-flight and reserved chunks per provider, including after an agent
// restart; the Broker computes the same facts internally for its own placement
// (inFlightByProvider).
func (s *Server) handleReservationList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	requestID := r.Header.Get(HeaderRequestID)
	callerID := ClusterIDFromContext(ctx)

	var list brokerv1alpha1.ReservationList
	if err := s.client.List(ctx, &list, client.InNamespace(s.namespace)); err != nil {
		s.log.Error(err, "list Reservations failed", "requestId", requestID)
		writeError(w, http.StatusInternalServerError, ErrorResponse{
			Code: ErrCodeInternalError, Message: "reservation list failed", RequestID: requestID,
		})
		return
	}

	out := ReservationListResponse{Reservations: []ReservationResponse{}}
	for i := range list.Items {
		if list.Items[i].Spec.ConsumerClusterID == callerID {
			out.Reservations = append(out.Reservations, s.bookingAnswer(&list.Items[i]))
		}
	}
	sort.Slice(out.Reservations, func(i, j int) bool {
		return out.Reservations[i].ReservationID < out.Reservations[j].ReservationID
	})
	writeJSON(w, http.StatusOK, out)
}

// -----------------------------------------------------------------------------
// 7.3.9 — DELETE /api/v1/reservations/{id}   (consumer — full release in 4g)
// -----------------------------------------------------------------------------

func (s *Server) handleReservationRelease(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	requestID := r.Header.Get(HeaderRequestID)
	resName := r.PathValue("id")
	callerID := ClusterIDFromContext(ctx)

	resv := &brokerv1alpha1.Reservation{}
	if err := s.client.Get(ctx, types.NamespacedName{Name: resName, Namespace: s.namespace}, resv); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusNotFound, ErrorResponse{
				Code:      ErrCodeNotFound,
				Message:   fmt.Sprintf("reservation %q not found", resName),
				RequestID: requestID,
			})
			return
		}
		s.log.Error(err, "get Reservation failed", "name", resName, "requestId", requestID)
		writeError(w, http.StatusInternalServerError, ErrorResponse{
			Code: ErrCodeInternalError, Message: "reservation read failed",
			RequestID: requestID,
		})
		return
	}

	if callerID != resv.Spec.ConsumerClusterID {
		writeError(w, http.StatusForbidden, ErrorResponse{
			Code:      ErrCodeForbidden,
			Message:   "only the consumer of a reservation may release it",
			RequestID: requestID,
		})
		return
	}

	chunks, err := parseChunksQuery(r.URL.Query().Get("chunks"))
	if err != nil {
		writeError(w, http.StatusBadRequest, ErrorResponse{
			Code: ErrCodeInvalidRequest, Message: err.Error(), RequestID: requestID,
		})
		return
	}
	// Step 4g supports full release only. Partial release lands once the
	// Reservation reconciler tracks remainingChunks (see docs/design.md
	// §7.3.9 — DELETE /api/v1/reservations/{id}?chunks=N).
	if chunks != 0 && chunks != resv.Spec.ChunkCount {
		writeError(w, http.StatusNotImplemented, ErrorResponse{
			Code: ErrCodeInternalError,
			Message: fmt.Sprintf("partial release is not implemented yet; pass chunks=%d or omit the query parameter",
				resv.Spec.ChunkCount),
			RequestID: requestID,
		})
		return
	}

	// Skip terminal phases — releasing an already-released reservation is a
	// no-op, not an error.
	switch resv.Status.Phase {
	case brokerv1alpha1.ReservationPhaseUnpeering,
		brokerv1alpha1.ReservationPhaseReleased,
		brokerv1alpha1.ReservationPhaseExpired,
		brokerv1alpha1.ReservationPhaseFailed:
		writeJSON(w, http.StatusAccepted, ReleaseResponse{
			ReservationID:       resv.Name,
			Status:              resv.Status.Phase,
			RemainingChunkCount: 0,
		})
		return
	}

	patched := resv.DeepCopy()
	patched.Status.Phase = brokerv1alpha1.ReservationPhaseUnpeering
	patched.Status.Message = "release requested by consumer"
	if err := s.client.Status().Update(ctx, patched); err != nil {
		s.log.Error(err, "update Reservation status to Unpeering failed",
			"name", resName, "requestId", requestID)
		writeError(w, http.StatusInternalServerError, ErrorResponse{
			Code: ErrCodeInternalError, Message: "reservation release failed",
			RequestID: requestID,
		})
		return
	}

	if err := s.giveBack(ctx, resv.Spec.ProviderClusterID, &resv.Spec); err != nil {
		s.log.Error(err, "give back reserved capacity failed",
			"clusterId", resv.Spec.ProviderClusterID, "amount", resv.Spec.Amount,
			"delta", -resv.Spec.ChunkCount, "requestId", requestID)
	} else {
		// Stamp the idempotency marker so the reconciler's handleTerminal
		// doesn't double-release the chunks when the Reservation lands
		// in Released / Failed / Expired downstream.
		if err := s.markChunksReleased(ctx, patched); err != nil {
			s.log.Error(err, "mark chunks-released annotation failed",
				"name", resName, "requestId", requestID)
		}
	}

	writeJSON(w, http.StatusAccepted, ReleaseResponse{
		ReservationID:       resv.Name,
		Status:              brokerv1alpha1.ReservationPhaseUnpeering,
		RemainingChunkCount: 0,
	})
}

// markChunksReleased patches the chunks-released annotation onto the
// Reservation so subsequent reconciles see that the API path has
// already credited the chunks back. Conflict-retry up to 3 times to
// ride out concurrent reconciler updates. Idempotent: the annotation
// is set, not appended.
func (s *Server) markChunksReleased(ctx context.Context, resv *brokerv1alpha1.Reservation) error {
	for attempt := 0; attempt < 3; attempt++ {
		fresh := &brokerv1alpha1.Reservation{}
		if err := s.client.Get(ctx, types.NamespacedName{
			Name: resv.Name, Namespace: resv.Namespace,
		}, fresh); err != nil {
			return err
		}
		if brokerv1alpha1.IsChunksReleased(fresh) {
			return nil
		}
		brokerv1alpha1.MarkChunksReleased(fresh)
		if err := s.client.Update(ctx, fresh); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		return nil
	}
	return errors.New("exhausted conflict retries setting chunks-released annotation")
}

// parseChunksQuery returns the integer value of the ?chunks=N query
// parameter, or 0 when absent. Negative or non-integer values are 400s.
func parseChunksQuery(raw string) (int32, error) {
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("chunks: %w", err)
	}
	if n < 0 {
		return 0, errors.New("chunks must be >= 0")
	}
	return int32(n), nil
}

// -----------------------------------------------------------------------------
// CR ↔ wire conversion
// -----------------------------------------------------------------------------

// bookingAnswer is the answer a consumer gets about one of its bookings: the
// Reservation, plus the edge site's name when this server discloses sites.
func (s *Server) bookingAnswer(r *brokerv1alpha1.Reservation) ReservationResponse {
	out := reservationResponseFromCR(r)
	if s.discloseSite {
		out.Site = r.Spec.Site
	}
	return out
}

func reservationResponseFromCR(r *brokerv1alpha1.Reservation) ReservationResponse {
	out := ReservationResponse{
		ReservationID:         r.Name,
		Status:                r.Status.Phase,
		ProviderClusterID:     r.Spec.ProviderClusterID,
		ProviderLiqoClusterID: r.Spec.ProviderLiqoClusterID,
		ConsumerClusterID:     r.Spec.ConsumerClusterID,
		ConsumerLiqoClusterID: r.Spec.ConsumerLiqoClusterID,
		ChunkCount:            r.Spec.ChunkCount,
		ChunkType:             r.Spec.ChunkType,
		Resources:             r.Spec.Resources,
		Amount:                r.Spec.Amount,
		VirtualNodeNames:      r.Status.VirtualNodeNames,
		Message:               r.Status.Message,
	}
	if r.Status.CreatedAt != nil {
		out.CreatedAt = *r.Status.CreatedAt
	} else {
		out.CreatedAt = r.CreationTimestamp
	}
	if r.Status.ExpiresAt != nil {
		out.ExpiresAt = r.Status.ExpiresAt
	}
	return out
}
