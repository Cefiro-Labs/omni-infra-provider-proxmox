// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package autoscaler

// Environment variables read by the autoscaler subcommand.
const (
	EnvClusterName              = "OMNI_CLUSTER_NAME"
	EnvListenAddress            = "AUTOSCALER_LISTEN_ADDRESS"
	EnvAutoscalerServiceAccount = "OMNI_AUTOSCALER_SERVICE_ACCOUNT_KEY"
	EnvRolloutServiceAccount    = "OMNI_ROLLOUT_SERVICE_ACCOUNT_KEY"
)

// DefaultListenAddress is the gRPC address the cluster-autoscaler sidecar dials by default.
const DefaultListenAddress = ":8086"
