// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package config describes the connection settings for Proxmox infra provider.
package config

import (
	"cmp"
	"fmt"
	"net/url"
	"os"
	"strconv"

	"go.yaml.in/yaml/v4"
)

// Environment variables that fill in the connection settings the config file leaves empty.
const (
	URLEnv                = "PROXMOX_URL"
	UsernameEnv           = "PROXMOX_USERNAME"
	PasswordEnv           = "PROXMOX_PASSWORD"
	RealmEnv              = "PROXMOX_REALM"
	TokenIDEnv            = "PROXMOX_TOKEN_ID"
	TokenSecretEnv        = "PROXMOX_TOKEN_SECRET"
	InsecureSkipVerifyEnv = "PROXMOX_INSECURE_SKIP_VERIFY"
)

// Config describes Proxmox provider configuration.
type Config struct {
	Proxmox Proxmox `yaml:"proxmox"`
}

// Proxmox is the config for accessing Proxmox API.
type Proxmox struct {
	// NodeGroups allows defining named logical groups of Proxmox nodes (e.g. "rack-1": ["pve1", "pve2"])
	// in addition to groups automatically discovered from Proxmox HA Groups, HA Rules, and SDN Zones.
	NodeGroups map[string][]string `yaml:"nodeGroups,omitempty"`

	URL string `yaml:"url"`

	Username string `yaml:"username,omitempty"`
	Password string `yaml:"password,omitempty"`
	Realm    string `yaml:"realm,omitempty"`

	TokenID     string `yaml:"tokenID,omitempty"`
	TokenSecret string `yaml:"tokenSecret,omitempty"`

	// Optional default VMID allocation range for VMs created by this provider.
	// Can also be overridden per MachineClass in Omni.
	MinVMID int `yaml:"minVMID,omitempty"`
	MaxVMID int `yaml:"maxVMID,omitempty"`

	InsecureSkipVerify bool `yaml:"insecureSkipVerify,omitempty"`
}

// Load reads the config file at path, if path is set, fills each connection setting it leaves empty
// from the PROXMOX_* environment variables, and validates the result.
//
// A value in the config file wins over the environment. When the file already configures one
// authentication method (username/password or tokenID/tokenSecret), only that method is completed
// from the environment, so credentials of the other method in the environment do not conflict with it.
func Load(path string) (Config, error) {
	var cfg Config

	if path != "" {
		f, err := os.Open(path)
		if err != nil {
			return Config{}, fmt.Errorf("failed to read Proxmox config file %q: %w", path, err)
		}

		defer f.Close() //nolint:errcheck

		decoder := yaml.NewDecoder(f)
		decoder.KnownFields(true)

		if err = decoder.Decode(&cfg); err != nil {
			return Config{}, fmt.Errorf("failed to read Proxmox config file %q: %w", path, err)
		}
	}

	if err := cfg.applyEnv(os.Getenv); err != nil {
		return Config{}, err
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func (c *Config) applyEnv(getenv func(string) string) error {
	p := &c.Proxmox

	filePassword := p.Username != "" || p.Password != ""
	fileToken := p.TokenID != "" || p.TokenSecret != ""

	p.URL = cmp.Or(p.URL, getenv(URLEnv))
	p.Realm = cmp.Or(p.Realm, getenv(RealmEnv))

	if !fileToken {
		p.Username = cmp.Or(p.Username, getenv(UsernameEnv))
		p.Password = cmp.Or(p.Password, getenv(PasswordEnv))
	}

	if !filePassword {
		p.TokenID = cmp.Or(p.TokenID, getenv(TokenIDEnv))
		p.TokenSecret = cmp.Or(p.TokenSecret, getenv(TokenSecretEnv))
	}

	// The file cannot tell an explicit false from an unset value, so the environment can only enable it.
	if v := getenv(InsecureSkipVerifyEnv); v != "" && !p.InsecureSkipVerify {
		insecure, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid %s value %q: %w", InsecureSkipVerifyEnv, v, err)
		}

		p.InsecureSkipVerify = insecure
	}

	return nil
}

// Validate rejects incomplete connection settings before starting any controllers.
func (c Config) Validate() error {
	p := c.Proxmox

	u, err := url.Parse(p.URL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("proxmox.url (or %s) must be an absolute HTTP(S) API URL without credentials, query, or fragment", URLEnv)
	}

	if err := p.validateAuthentication(); err != nil {
		return err
	}

	return ValidateVMIDRange(p.MinVMID, p.MaxVMID)
}

func (p Proxmox) validateAuthentication() error {
	passwordAuth := p.Username != "" || p.Password != ""

	tokenAuth := p.TokenID != "" || p.TokenSecret != ""
	if passwordAuth == tokenAuth {
		return fmt.Errorf("configure exactly one Proxmox authentication method: username/password or tokenID/tokenSecret, " +
			"in the config file or through the PROXMOX_* environment variables")
	}

	if passwordAuth && (p.Username == "" || p.Password == "") {
		return fmt.Errorf("proxmox.username and proxmox.password must both be set")
	}

	if tokenAuth && (p.TokenID == "" || p.TokenSecret == "") {
		return fmt.Errorf("proxmox.tokenID and proxmox.tokenSecret must both be set")
	}

	return nil
}

// ValidateVMIDRange checks provider defaults and per-machine overrides alike.
func ValidateVMIDRange(minID, maxID int) error {
	for _, bound := range []int{minID, maxID} {
		if bound != 0 && (bound < 100 || bound > 999999999) {
			return fmt.Errorf("VMID bounds must be between 100 and 999999999 (0 means unset)")
		}
	}

	if maxID != 0 && minID > maxID {
		return fmt.Errorf("minimum VMID cannot exceed maximum VMID")
	}

	return nil
}
