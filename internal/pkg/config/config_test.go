// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package config_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/config"
)

func TestValidateConnectionSettings(t *testing.T) {
	valid := config.Proxmox{URL: "https://pve.example:8006/api2/json", TokenID: "provider@pve!omni", TokenSecret: "example"}
	require.NoError(t, (config.Config{Proxmox: valid}).Validate())

	for _, change := range []func(*config.Proxmox){
		func(p *config.Proxmox) { p.URL = "pve.example:8006" },
		func(p *config.Proxmox) { p.URL = "https://user:pass@pve.example" },
		func(p *config.Proxmox) { p.TokenSecret = "" },
		func(p *config.Proxmox) { p.Username = "root"; p.Password = "example" },
		func(p *config.Proxmox) { p.MinVMID = 99 },
		func(p *config.Proxmox) { p.MinVMID = 500; p.MaxVMID = 400 },
	} {
		p := valid
		change(&p)
		require.Error(t, (config.Config{Proxmox: p}).Validate())
	}
}

func clearEnv(t *testing.T) {
	t.Helper()

	for _, env := range []string{
		config.URLEnv, config.UsernameEnv, config.PasswordEnv, config.RealmEnv,
		config.TokenIDEnv, config.TokenSecretEnv, config.InsecureSkipVerifyEnv,
	} {
		t.Setenv(env, "")
	}
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

func TestLoadEnvOnly(t *testing.T) {
	clearEnv(t)
	t.Setenv(config.URLEnv, "https://pve:8006/api2/json")
	t.Setenv(config.TokenIDEnv, "omni@pve!provider")
	t.Setenv(config.TokenSecretEnv, "secret")
	t.Setenv(config.InsecureSkipVerifyEnv, "true")

	cfg, err := config.Load("")
	require.NoError(t, err)

	assert.Equal(t, config.Proxmox{
		URL:                "https://pve:8006/api2/json",
		TokenID:            "omni@pve!provider",
		TokenSecret:        "secret",
		InsecureSkipVerify: true,
	}, cfg.Proxmox)
}

func TestLoadFileWithSecretFromEnv(t *testing.T) {
	clearEnv(t)
	t.Setenv(config.UsernameEnv, "ignored")
	t.Setenv(config.PasswordEnv, "from-env")

	path := writeConfig(t, `proxmox:
  url: https://pve:8006/api2/json
  username: omni
  realm: pve
  minVMID: 1000
  nodeGroups:
    rack-1: [pve1, pve2]
`)

	cfg, err := config.Load(path)
	require.NoError(t, err)

	assert.Equal(t, "omni", cfg.Proxmox.Username, "the file wins over the environment")
	assert.Equal(t, "from-env", cfg.Proxmox.Password, "the environment fills what the file leaves empty")
	assert.Equal(t, "pve", cfg.Proxmox.Realm)
	assert.Equal(t, 1000, cfg.Proxmox.MinVMID)
	assert.Equal(t, []string{"pve1", "pve2"}, cfg.Proxmox.NodeGroups["rack-1"])
}

func TestLoadFileAuthMethodIgnoresOtherMethodInEnv(t *testing.T) {
	clearEnv(t)
	t.Setenv(config.TokenIDEnv, "omni@pve!provider")
	t.Setenv(config.TokenSecretEnv, "secret")

	path := writeConfig(t, `proxmox:
  url: https://pve:8006/api2/json
  username: root
  password: pw
`)

	cfg, err := config.Load(path)
	require.NoError(t, err)

	assert.Empty(t, cfg.Proxmox.TokenID)
	assert.Empty(t, cfg.Proxmox.TokenSecret)
}

func TestLoadErrors(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		name string
		err  string
	}{
		{
			name: "no url",
			env:  map[string]string{config.UsernameEnv: "root", config.PasswordEnv: "pw"},
			err:  "PROXMOX_URL",
		},
		{
			name: "both methods from env",
			env: map[string]string{
				config.URLEnv: "https://pve", config.UsernameEnv: "root", config.PasswordEnv: "pw",
				config.TokenIDEnv: "root@pam!t", config.TokenSecretEnv: "s",
			},
			err: "exactly one Proxmox authentication method",
		},
		{
			name: "incomplete credentials",
			env:  map[string]string{config.URLEnv: "https://pve", config.UsernameEnv: "root"},
			err:  "must both be set",
		},
		{
			name: "invalid bool",
			env: map[string]string{
				config.URLEnv: "https://pve", config.UsernameEnv: "root", config.PasswordEnv: "pw",
				config.InsecureSkipVerifyEnv: "maybe",
			},
			err: "invalid PROXMOX_INSECURE_SKIP_VERIFY",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)

			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			_, err := config.Load("")
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	clearEnv(t)

	path := writeConfig(t, `proxmox:
  url: https://pve:8006/api2/json
  tokenId: typo
`)

	_, err := config.Load(path)
	require.ErrorContains(t, err, "failed to read Proxmox config file")
}

func TestLoadMissingFile(t *testing.T) {
	clearEnv(t)

	_, err := config.Load(filepath.Join(t.TempDir(), "missing.yaml"))
	require.ErrorContains(t, err, "failed to read Proxmox config file")
}

func TestLoadFeatureSections(t *testing.T) {
	clearEnv(t)

	path := writeConfig(t, `proxmox:
  url: https://pve:8006/api2/json
  tokenID: omni@pve!provider
  tokenSecret: secret
capacity:
  mode: enforce
  memoryOvercommitRatio: 1.5
cleanup:
  interval: 1h
  orphanGracePeriod: 45m
  isoMinAge: 48h
  deleteStaleISOs: true
autoReplace:
  interval: 2m
  maxRecoveries: -1
security:
  allowedExtensions: ["siderolabs/*"]
  verifyISOChecksums: true
`)

	cfg, err := config.Load(path)
	require.NoError(t, err)

	assert.Equal(t, "enforce", cfg.Capacity.Mode)
	assert.InDelta(t, 1.5, cfg.Capacity.MemoryOvercommitRatio, 0)
	assert.Equal(t, time.Hour, cfg.Cleanup.Interval)
	assert.Equal(t, 45*time.Minute, cfg.Cleanup.OrphanGracePeriod)
	assert.Equal(t, 48*time.Hour, cfg.Cleanup.ISOMinAge)
	assert.True(t, cfg.Cleanup.DeleteStaleISOs)
	assert.False(t, cfg.Cleanup.DeleteOrphanVMs)
	assert.Equal(t, 2*time.Minute, cfg.AutoReplace.Interval)
	assert.Equal(t, -1, cfg.AutoReplace.MaxRecoveries)
	assert.Equal(t, []string{"siderolabs/*"}, cfg.Security.AllowedExtensions)
	assert.True(t, cfg.Security.VerifyISOChecksums)
}

func TestFeatureDefaultsChangeNothing(t *testing.T) {
	clearEnv(t)

	cfg, err := config.Load(writeConfig(t, `proxmox:
  url: https://pve:8006/api2/json
  tokenID: omni@pve!provider
  tokenSecret: secret
`))
	require.NoError(t, err)

	assert.Equal(t, config.Capacity{}, cfg.Capacity)
	assert.Equal(t, config.Cleanup{}, cfg.Cleanup)
	assert.Equal(t, config.AutoReplace{}, cfg.AutoReplace)
	assert.Equal(t, config.Security{}, cfg.Security)
	assert.Equal(t, config.DefaultShutdownTimeout, cfg.Deprovision.EffectiveShutdownTimeout())
}

func TestShutdownTimeout(t *testing.T) {
	for value, want := range map[string]time.Duration{"0s": 0, "2m": 2 * time.Minute} {
		t.Run(value, func(t *testing.T) {
			clearEnv(t)

			cfg, err := config.Load(writeConfig(t, `proxmox:
  url: https://pve:8006/api2/json
  tokenID: omni@pve!provider
  tokenSecret: secret
deprovision:
  shutdownTimeout: `+value+"\n"))
			require.NoError(t, err)
			assert.Equal(t, want, cfg.Deprovision.EffectiveShutdownTimeout())
		})
	}
}

func TestLoadRejectsInvalidFeatureSettings(t *testing.T) {
	for name, section := range map[string]string{
		"capacity mode":   "capacity:\n  mode: strict\n",
		"negative ratio":  "capacity:\n  memoryOvercommitRatio: -1\n",
		"short cleanup":   "cleanup:\n  interval: 10s\n",
		"negative grace":  "cleanup:\n  interval: 1h\n  orphanGracePeriod: -1m\n",
		"short recovery":  "autoReplace:\n  interval: 1s\n",
		"bad duration":    "cleanup:\n  interval: soon\n",
		"short shutdown":  "deprovision:\n  shutdownTimeout: 10ms\n",
		"long shutdown":   "deprovision:\n  shutdownTimeout: 1h\n",
		"minus shutdown":  "deprovision:\n  shutdownTimeout: -5s\n",
		"unknown setting": "cleanup:\n  deleteEverything: true\n",
	} {
		t.Run(name, func(t *testing.T) {
			clearEnv(t)

			_, err := config.Load(writeConfig(t, `proxmox:
  url: https://pve:8006/api2/json
  tokenID: omni@pve!provider
  tokenSecret: secret
`+section))
			require.Error(t, err)
		})
	}
}
