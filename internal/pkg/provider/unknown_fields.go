// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package provider

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"go.uber.org/zap"

	"github.com/cefiro-labs/omni-infra-provider-proxmox/internal/pkg/provider/resources"
)

// warnUnknownFields logs provider data fields the provider does not know. They are ignored, so a
// misspelled field would otherwise silently leave its default in place.
func warnUnknownFields(logger *zap.Logger, pctx provision.Context[*resources.Machine]) {
	var raw map[string]any
	if err := pctx.UnmarshalProviderData(&raw); err != nil {
		return
	}

	if unknown := unknownFields(raw, reflect.TypeFor[Data](), ""); len(unknown) > 0 {
		logger.Warn("the Machine Class has fields this provider does not know; they are ignored (check their spelling)",
			zap.Strings("fields", unknown))
	}
}

// unknownFields returns the sorted paths (e.g. "disks[1].sise") in raw that t has no yaml field for.
func unknownFields(raw map[string]any, t reflect.Type, prefix string) []string {
	known := yamlFields(t)

	var unknown []string

	for key, value := range raw {
		// Headings of the Omni form, which can be saved with the class.
		if strings.HasPrefix(key, "_section_") {
			continue
		}

		field, ok := known[key]
		if !ok {
			unknown = append(unknown, prefix+key)

			continue
		}

		unknown = append(unknown, unknownNestedFields(value, field, prefix+key)...)
	}

	slices.Sort(unknown)

	return unknown
}

func unknownNestedFields(value any, t reflect.Type, path string) []string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	switch v := value.(type) {
	case map[string]any:
		if t.Kind() == reflect.Struct {
			return unknownFields(v, t, path+".")
		}
	case []any:
		if t.Kind() != reflect.Slice {
			return nil
		}

		var unknown []string

		for i, item := range v {
			unknown = append(unknown, unknownNestedFields(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i))...)
		}

		return unknown
	}

	return nil
}

// yamlFields maps the yaml names of a struct's fields to their types.
func yamlFields(t reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type, t.NumField())

	for field := range t.Fields() {
		if !field.IsExported() {
			continue
		}

		name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")

		switch name {
		case "-":
		case "":
			fields[strings.ToLower(field.Name)] = field.Type
		default:
			fields[name] = field.Type
		}
	}

	return fields
}
