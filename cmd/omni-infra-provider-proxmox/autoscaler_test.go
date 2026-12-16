// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package main

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

func TestAutoscalerSubcommandRegistered(t *testing.T) {
	cmd, _, err := rootCmd.Find([]string{"autoscaler"})
	require.NoError(t, err)
	assert.Same(t, autoscalerCmd, cmd)

	for _, name := range []string{"cluster", "listen-address", "omni-service-account-key", "config-file", "provider-id", "capacity-gate"} {
		assert.NotNil(t, autoscalerCmd.Flags().Lookup(name), name)
	}
}

// Registering the subcommand must not change how the provider itself parses its arguments.
func TestRootCommandStillAcceptsArbitraryArgs(t *testing.T) {
	require.NoError(t, rootCmd.ValidateArgs([]string{"something"}))

	cmd, _, err := rootCmd.Find([]string{"--config-file", "/config.yaml"})
	require.NoError(t, err)
	assert.Same(t, rootCmd, cmd)

	assert.True(t, rootCmd.CompletionOptions.DisableDefaultCmd)
}

func TestRunAutoscalerValidatesRequiredSettings(t *testing.T) {
	saved := autoscalerCfg

	t.Cleanup(func() { autoscalerCfg = saved })

	for _, tc := range []struct {
		mutate  func()
		wantErr string
	}{
		{mutate: func() { autoscalerCfg.cluster = " " }, wantErr: "--cluster"},
		{mutate: func() { autoscalerCfg.omniAPIEndpoint = "" }, wantErr: "--omni-api-endpoint"},
		{mutate: func() { autoscalerCfg.serviceAccountKey = "" }, wantErr: "Operator role"},
		{mutate: func() { autoscalerCfg.providerID = "" }, wantErr: "--provider-id"},
	} {
		autoscalerCfg = saved
		autoscalerCfg.cluster = "c"
		autoscalerCfg.omniAPIEndpoint = "https://omni.example.com"
		autoscalerCfg.serviceAccountKey = "key"
		autoscalerCfg.providerID = "proxmox"

		tc.mutate()

		err := runAutoscaler(&cobra.Command{}, zaptest.NewLogger(t))
		require.ErrorContains(t, err, tc.wantErr)
	}
}
