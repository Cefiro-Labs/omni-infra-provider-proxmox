// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Portions derived from github.com/bearbinary/omni-infra-provider-truenas
// (cmd/omni-infra-provider-truenas/autoscaler.go), Copyright (c) 2026 Bear Binary, MIT License.

package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/luthermonson/go-proxmox"
	"github.com/siderolabs/omni/client/pkg/client"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/autoscaler"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/config"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/observability"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/meta"
	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/version"
)

var autoscalerCfg struct {
	omniAPIEndpoint    string
	serviceAccountKey  string
	cluster            string
	listenAddress      string
	metricsAddress     string
	configFile         string
	providerID         string
	insecureSkipVerify bool
	capacityGate       bool
}

var autoscalerCmd = &cobra.Command{
	Use:   "autoscaler",
	Short: "EXPERIMENTAL: Cluster Autoscaler external-gRPC cloud provider for Omni MachineSets (scale-up only)",
	Long: `Serves the Kubernetes Cluster Autoscaler external-gRPC cloud provider API for one Omni cluster.
Pending-pod pressure grows the machine count of worker MachineSets whose MachineClass opts in with the
proxmox.omni.siderolabs.io/autoscale-min and autoscale-max annotations, after a Proxmox free-memory check.
Scale-down is not supported. See docs/autoscaler.md.`,
	SilenceUsage: true,
	Args:         cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		logger, err := zap.NewProductionConfig().Build(zap.AddStacktrace(zapcore.ErrorLevel))
		if err != nil {
			return fmt.Errorf("failed to create logger: %w", err)
		}
		defer logger.Sync() //nolint:errcheck

		return runAutoscaler(cmd, logger)
	},
}

func runAutoscaler(cmd *cobra.Command, logger *zap.Logger) error {
	cfg := autoscalerCfg

	cfg.cluster = strings.TrimSpace(cfg.cluster)
	if cfg.cluster == "" {
		return fmt.Errorf("--cluster (or %s) is required: the Omni cluster this autoscaler manages", autoscaler.EnvClusterName)
	}

	if cfg.omniAPIEndpoint == "" {
		return errors.New("--omni-api-endpoint (or OMNI_ENDPOINT) is required")
	}

	if cfg.serviceAccountKey == "" {
		return fmt.Errorf("--omni-service-account-key (or %s / %s) is required: an Omni service account key with the Operator role",
			autoscaler.EnvAutoscalerServiceAccount, autoscaler.EnvRolloutServiceAccount)
	}

	if cfg.providerID == "" {
		return errors.New("--provider-id cannot be empty")
	}

	metrics := observability.NewMetrics()
	metrics.ProviderInfo.WithLabelValues(version.Tag, cfg.providerID).Set(1)
	autoscaler.SetMetricsRecorder(observability.NewAutoscalerRecorder(metrics))

	if cfg.metricsAddress != "" {
		// The autoscaler has no backend of its own to probe: readiness only means the process serves.
		srv := observability.NewServer(func(context.Context) error { return nil }, metrics, logger)

		go func() {
			if serveErr := srv.Run(cmd.Context(), cfg.metricsAddress); serveErr != nil {
				logger.Error("health and metrics endpoint stopped", zap.String("addr", cfg.metricsAddress), zap.Error(serveErr))
			}
		}()
	}

	var (
		gate       autoscaler.CapacityQuery
		nodeGroups map[string][]string
	)

	if cfg.capacityGate {
		proxmoxConfig, loadErr := config.Load(cfg.configFile)
		if loadErr != nil {
			return fmt.Errorf("the capacity gate needs Proxmox access (or pass --capacity-gate=false): %w", loadErr)
		}

		gate = autoscaler.NewProxmoxCapacity(newAutoscalerProxmoxClient(proxmoxConfig, logger))
		nodeGroups = proxmoxConfig.Proxmox.NodeGroups
	} else {
		logger.Warn("capacity gate disabled: scale-ups proceed without checking Proxmox free memory")
	}

	omniClient, err := client.New(cfg.omniAPIEndpoint,
		client.WithInsecureSkipTLSVerify(cfg.insecureSkipVerify),
		client.WithServiceAccount(cfg.serviceAccountKey),
	)
	if err != nil {
		return fmt.Errorf("failed to create Omni client: %w", err)
	}
	defer omniClient.Close() //nolint:errcheck

	st := omniClient.Omni().State()

	logger.Info("autoscaler EXPERIMENTAL: scale-up only, see docs/autoscaler.md",
		zap.String("cluster", cfg.cluster),
		zap.String("listen", cfg.listenAddress),
		zap.String("providerID", cfg.providerID),
		zap.Bool("capacityGate", gate != nil),
		zap.String("version", version.Tag),
	)

	discoverer := autoscaler.NewDiscoverer(st, cfg.cluster, cfg.providerID, nodeGroups, logger)
	server := autoscaler.NewServer(logger, cfg.listenAddress, cfg.cluster, st, gate, discoverer, autoscaler.NewScaleWriter(st))

	return server.Listen(cmd.Context())
}

func newAutoscalerProxmoxClient(cfg config.Config, logger *zap.Logger) *proxmox.Client {
	var opts []proxmox.Option

	switch {
	case cfg.Proxmox.Password != "" && cfg.Proxmox.Username != "":
		opts = append(opts, proxmox.WithCredentials(&proxmox.Credentials{
			Username: cfg.Proxmox.Username,
			Password: cfg.Proxmox.Password,
			Realm:    cfg.Proxmox.Realm,
		}))
	case cfg.Proxmox.TokenID != "" && cfg.Proxmox.TokenSecret != "":
		opts = append(opts, proxmox.WithAPIToken(cfg.Proxmox.TokenID, cfg.Proxmox.TokenSecret))
	}

	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert,errcheck
	if cfg.Proxmox.InsecureSkipVerify {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec

		logger.Info("using insecure connection to Proxmox")
	}

	opts = append(opts, proxmox.WithHTTPClient(&http.Client{Timeout: 30 * time.Second, Transport: transport}))

	return proxmox.NewClient(cfg.Proxmox.URL, opts...)
}

func init() {
	flags := autoscalerCmd.Flags()

	flags.StringVar(&autoscalerCfg.omniAPIEndpoint, "omni-api-endpoint", os.Getenv("OMNI_ENDPOINT"), "the endpoint of the Omni API; defaults to OMNI_ENDPOINT.")
	flags.StringVar(&autoscalerCfg.serviceAccountKey, "omni-service-account-key",
		cmp.Or(os.Getenv(autoscaler.EnvAutoscalerServiceAccount), os.Getenv(autoscaler.EnvRolloutServiceAccount)),
		"Omni service account key with the Operator role (reads MachineSets/MachineClasses, scales MachineSets); defaults to "+
			autoscaler.EnvAutoscalerServiceAccount+", then "+autoscaler.EnvRolloutServiceAccount+".")
	flags.BoolVar(&autoscalerCfg.insecureSkipVerify, "insecure-skip-verify", false, "ignores untrusted certs on Omni side")
	flags.StringVar(&autoscalerCfg.cluster, "cluster", os.Getenv(autoscaler.EnvClusterName), "the Omni cluster whose MachineSets are autoscaled; defaults to "+autoscaler.EnvClusterName+".")
	flags.StringVar(&autoscalerCfg.listenAddress, "listen-address", cmp.Or(os.Getenv(autoscaler.EnvListenAddress), autoscaler.DefaultListenAddress),
		"gRPC address the cluster-autoscaler sidecar dials; defaults to "+autoscaler.EnvListenAddress+" or "+autoscaler.DefaultListenAddress+".")
	flags.StringVar(&autoscalerCfg.metricsAddress, "health-listen-address", envOr("HEALTH_LISTEN_ADDR", ":8081"),
		"address serving /healthz, /readyz and /metrics (empty disables); defaults to HEALTH_LISTEN_ADDR.")
	flags.StringVar(&autoscalerCfg.configFile, "config-file", "", "Proxmox provider config (same file as the provider); PROXMOX_* env vars fill what it leaves empty.")
	flags.StringVar(&autoscalerCfg.providerID, "provider-id", meta.ProviderID, "infra provider ID the autoscaled MachineClasses must target (the provider's --id).")
	flags.BoolVar(&autoscalerCfg.capacityGate, "capacity-gate", true, "check Proxmox free memory before scaling up (needs Proxmox access).")

	// Adding a subcommand must not change how the provider itself is invoked: without an Args
	// validator cobra would start rejecting positional arguments the provider used to ignore,
	// and it would add a "completion" command.
	if rootCmd.Args == nil {
		rootCmd.Args = cobra.ArbitraryArgs
	}

	rootCmd.CompletionOptions.DisableDefaultCmd = true

	rootCmd.AddCommand(autoscalerCmd)
}
