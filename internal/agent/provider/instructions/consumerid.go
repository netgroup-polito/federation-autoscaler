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

package instructions

import (
	"errors"

	"github.com/go-logr/logr"

	brokerapi "github.com/netgroup-polito/federation-autoscaler/internal/broker/api"
)

// resolveConsumerLiqoID returns the cluster ID liqoctl must key peering-user
// credentials on: the consumer's LIQO cluster ID when the instruction carries
// one, otherwise the Broker-facing consumerClusterId (single-ID deployments
// where the two coincide). The fallback is logged loudly: an instruction
// without its Liqo ID means upstream data loss, and keying on the wrong
// identity fails with a confusing liqoctl error.
func resolveConsumerLiqoID(in *brokerapi.InstructionView, logger logr.Logger) (string, error) {
	if in.ConsumerLiqoClusterID != "" {
		return in.ConsumerLiqoClusterID, nil
	}
	logger.Info("instruction is missing consumerLiqoClusterID; falling back to the Broker-facing consumerClusterId",
		"reservationId", in.ReservationID, "consumerClusterId", in.ConsumerClusterID)
	if in.ConsumerClusterID == "" {
		return "", errors.New("instruction is missing consumerLiqoClusterId and consumerClusterId")
	}
	return in.ConsumerClusterID, nil
}
