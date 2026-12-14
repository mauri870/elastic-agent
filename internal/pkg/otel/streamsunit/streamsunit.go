// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License 2.0;
// you may not use this file except in compliance with the Elastic License 2.0.

// Package streamsunit compiles a Streams Unit written in the streams section of the agent
// configuration into OpenTelemetry Collector configuration, and merges it into the
// collector configuration the OTel manager runs.
//
// The package needs the transpiler built with the nocollector tag: the agent does not carry
// the collector components the transpiler validates against, because its own collector is a
// separate binary.
package streamsunit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.opentelemetry.io/collector/confmap"
	"gopkg.in/yaml.v3"

	"github.com/elastic/streams-transpiler/pkg/transpiler"
)

// Key is the top-level key of the agent configuration that holds the unit.
const Key = "streams"

// pathKey names a unit file, as an alternative to writing the unit inline. A unit has no key of
// this name, so a section with only this key is a reference.
const pathKey = "path"

// collectorSections are the top-level collector sections whose entries are named components.
var collectorSections = []string{"receivers", "processors", "exporters", "connectors", "extensions"}

// Logger is the part of the agent logger the package needs.
type Logger interface {
	Warnf(format string, args ...any)
}

// Apply compiles the unit in the Key section of conf and returns conf without that section and
// with the collector configuration of the unit merged in. A relative unit path is resolved
// against baseDir. A conf without the section is returned as it is.
//
// A unit that does not compile is an error that lists every error diagnostic. The unit shares the
// collector with the configuration around it, so a component or a pipeline that both define is
// an error as well, and not a silent override.
func Apply(ctx context.Context, conf *confmap.Conf, baseDir string, logger Logger) (*confmap.Conf, error) {
	if conf == nil || !conf.IsSet(Key) {
		return conf, nil
	}

	source, err := unitSource(conf.Get(Key), baseDir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", Key, err)
	}

	result, err := transpiler.Compile(ctx, source, transpiler.Options{}.WithTarget(transpiler.OnPremTarget()))
	if err != nil {
		return nil, fmt.Errorf("%s: compiling the unit: %w", Key, err)
	}
	var failures []string
	for _, diagnostic := range result.Diagnostics {
		switch diagnostic.Severity {
		case transpiler.SeverityError:
			failures = append(failures, transpiler.FormatDiagnostic(diagnostic, "error"))
		case transpiler.SeverityWarning:
			logger.Warnf("%s", transpiler.FormatDiagnostic(diagnostic, "warning"))
		}
	}
	if len(failures) > 0 {
		return nil, fmt.Errorf("%s: the unit has errors:\n%s", Key, strings.Join(failures, "\n"))
	}

	var unit map[string]any
	if err := yaml.Unmarshal(result.Config, &unit); err != nil {
		return nil, fmt.Errorf("%s: reading the compiled unit: %w", Key, err)
	}

	base := conf.ToStringMap()
	delete(base, Key)
	merged, err := merge(base, unit)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", Key, err)
	}
	return confmap.NewFromStringMap(merged), nil
}

// unitSource returns the DSL document of a streams section: the file it names, or the section
// itself.
func unitSource(section any, baseDir string) ([]byte, error) {
	unit, ok := section.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected a unit or a %q reference, got %T", pathKey, section)
	}
	if path, ok := unit[pathKey].(string); ok && len(unit) == 1 {
		if !filepath.IsAbs(path) {
			path = filepath.Join(baseDir, path)
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading the unit: %w", err)
		}
		return source, nil
	}
	return yaml.Marshal(unit)
}

// merge adds the collector configuration of the unit to base. Both are collector configurations.
func merge(base, unit map[string]any) (map[string]any, error) {
	merged := make(map[string]any, len(base))
	for key, value := range base {
		merged[key] = value
	}

	var conflicts []error
	for key, value := range unit {
		current, exists := merged[key]
		if !exists {
			merged[key] = value
			continue
		}
		currentMap, currentOK := current.(map[string]any)
		valueMap, valueOK := value.(map[string]any)
		if !currentOK || !valueOK {
			conflicts = append(conflicts, fmt.Errorf("%q is set by the unit and by the configuration around it", key))
			continue
		}
		if key == "service" {
			service, err := mergeService(currentMap, valueMap)
			if err != nil {
				conflicts = append(conflicts, err)
				continue
			}
			merged[key] = service
			continue
		}
		if !slices.Contains(collectorSections, key) {
			conflicts = append(conflicts, fmt.Errorf("%q is set by the unit and by the configuration around it", key))
			continue
		}
		combined, err := mergeEntries(key, currentMap, valueMap)
		if err != nil {
			conflicts = append(conflicts, err)
			continue
		}
		merged[key] = combined
	}
	return merged, errors.Join(conflicts...)
}

// mergeEntries merges the named entries of one section, and fails on a name both define.
func mergeEntries(section string, base, unit map[string]any) (map[string]any, error) {
	combined := make(map[string]any, len(base)+len(unit))
	for name, value := range base {
		combined[name] = value
	}
	var conflicts []error
	for name, value := range unit {
		if _, exists := combined[name]; exists {
			conflicts = append(conflicts, fmt.Errorf("%s %q is defined by the unit and by the configuration around it", section, name))
			continue
		}
		combined[name] = value
	}
	return combined, errors.Join(conflicts...)
}

// mergeService merges the service sections. The pipelines are named entries. The extensions are
// lists, which are joined, and an extension both list stays once. Anything else both set is a
// conflict.
func mergeService(base, unit map[string]any) (map[string]any, error) {
	combined := make(map[string]any, len(base))
	for key, value := range base {
		combined[key] = value
	}
	var conflicts []error
	for key, value := range unit {
		current, exists := combined[key]
		if !exists {
			combined[key] = value
			continue
		}
		switch key {
		case "pipelines":
			currentMap, currentOK := current.(map[string]any)
			valueMap, valueOK := value.(map[string]any)
			if !currentOK || !valueOK {
				conflicts = append(conflicts, fmt.Errorf("service %q is set by the unit and by the configuration around it", key))
				continue
			}
			pipelines, err := mergeEntries("pipeline", currentMap, valueMap)
			if err != nil {
				conflicts = append(conflicts, err)
				continue
			}
			combined[key] = pipelines
		case "extensions":
			currentList, currentOK := current.([]any)
			valueList, valueOK := value.([]any)
			if !currentOK || !valueOK {
				conflicts = append(conflicts, fmt.Errorf("service %q is set by the unit and by the configuration around it", key))
				continue
			}
			joined := slices.Clone(currentList)
			for _, extension := range valueList {
				if !slices.Contains(joined, extension) {
					joined = append(joined, extension)
				}
			}
			combined[key] = joined
		default:
			conflicts = append(conflicts, fmt.Errorf("service %q is set by the unit and by the configuration around it", key))
		}
	}
	return combined, errors.Join(conflicts...)
}
