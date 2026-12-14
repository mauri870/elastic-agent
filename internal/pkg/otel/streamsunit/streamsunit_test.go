// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License 2.0;
// you may not use this file except in compliance with the Elastic License 2.0.

package streamsunit

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/confmap"
	"gopkg.in/yaml.v3"
)

const unitYAML = `
sources:
  - id: app-logs
    type: file
    supported_telemetry: [logs]
    config:
      - name: include
        value: [/var/log/app/*.log]
processors:
  - id: tag
    type: set
    supported_telemetry: [logs]
    config:
      - name: operations
        value:
          - location: attributes
            action: upsert
            path: environment
            value: local
destinations:
  - id: console
    type: debug
    supported_telemetry: [logs]
pipelines:
  - id: main
    supported_telemetry: [logs]
    config:
      - name: sources
        value: [app-logs]
      - name: processors
        value: [tag]
      - name: routes
        value:
          - destinations: [console]
`

type recordingLogger struct{ warnings []string }

func (l *recordingLogger) Warnf(format string, _ ...any) { l.warnings = append(l.warnings, format) }

func unitSection(t *testing.T, source string) map[string]any {
	t.Helper()
	var section map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(source), &section))
	return section
}

func TestApplyWithoutUnitReturnsTheConfigurationAsItIs(t *testing.T) {
	conf := confmap.NewFromStringMap(map[string]any{"receivers": map[string]any{"nop": map[string]any{}}})

	got, err := Apply(t.Context(), conf, t.TempDir(), &recordingLogger{})

	require.NoError(t, err)
	assert.Same(t, conf, got)

	got, err = Apply(t.Context(), nil, t.TempDir(), &recordingLogger{})
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestApplyCompilesAnInlineUnitAndRemovesTheSection(t *testing.T) {
	conf := confmap.NewFromStringMap(map[string]any{Key: unitSection(t, unitYAML)})

	got, err := Apply(t.Context(), conf, t.TempDir(), &recordingLogger{})

	require.NoError(t, err)
	assert.False(t, got.IsSet(Key))
	assert.True(t, got.IsSet("receivers::filelog/app-logs"))
	assert.True(t, got.IsSet("processors::transform/tag"))
	assert.True(t, got.IsSet("exporters::debug/console"))
	assert.Equal(t, []any{"filelog/app-logs"}, got.Get("service::pipelines::logs/main::receivers"))
}

func TestApplyReadsAUnitFileRelativeToTheBaseDirectory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "units"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "units", "app.yml"), []byte(unitYAML), 0o600))
	conf := confmap.NewFromStringMap(map[string]any{Key: map[string]any{"path": "units/app.yml"}})

	got, err := Apply(t.Context(), conf, dir, &recordingLogger{})

	require.NoError(t, err)
	assert.True(t, got.IsSet("service::pipelines::logs/main"))
}

func TestApplyReportsAMissingUnitFile(t *testing.T) {
	conf := confmap.NewFromStringMap(map[string]any{Key: map[string]any{"path": "missing.yml"}})

	_, err := Apply(t.Context(), conf, t.TempDir(), &recordingLogger{})

	require.ErrorContains(t, err, "reading the unit")
}

func TestApplyRejectsASectionThatIsNotAUnit(t *testing.T) {
	conf := confmap.NewFromStringMap(map[string]any{Key: "units/app.yml"})

	_, err := Apply(t.Context(), conf, t.TempDir(), &recordingLogger{})

	require.ErrorContains(t, err, "expected a unit")
}

func TestApplyListsTheErrorsOfAUnitThatDoesNotCompile(t *testing.T) {
	section := unitSection(t, unitYAML)
	section["sources"].([]any)[0].(map[string]any)["type"] = "no-such-type"
	conf := confmap.NewFromStringMap(map[string]any{Key: section})

	got, err := Apply(t.Context(), conf, t.TempDir(), &recordingLogger{})

	require.Error(t, err)
	assert.Nil(t, got)
	assert.ErrorContains(t, err, "the unit has errors")
	assert.ErrorContains(t, err, "app-logs")
}

func TestApplyEmptySectionIsNoUnit(t *testing.T) {
	conf := confmap.NewFromStringMap(map[string]any{Key: map[string]any{}})

	got, err := Apply(t.Context(), conf, t.TempDir(), &recordingLogger{})

	require.NoError(t, err)
	assert.False(t, got.IsSet(Key))
}

func TestApplyStopsWhenTheContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	conf := confmap.NewFromStringMap(map[string]any{Key: unitSection(t, unitYAML)})

	_, err := Apply(ctx, conf, t.TempDir(), &recordingLogger{})

	require.ErrorIs(t, err, context.Canceled)
}

func TestApplyKeepsTheConfigurationAroundTheUnit(t *testing.T) {
	conf := confmap.NewFromStringMap(map[string]any{
		Key:         unitSection(t, unitYAML),
		"receivers": map[string]any{"otlp": map[string]any{}},
		"exporters": map[string]any{"nop": map[string]any{}},
		"service": map[string]any{
			"extensions": []any{"health_check"},
			"pipelines": map[string]any{
				"traces": map[string]any{"receivers": []any{"otlp"}, "exporters": []any{"nop"}},
			},
		},
	})

	got, err := Apply(t.Context(), conf, t.TempDir(), &recordingLogger{})

	require.NoError(t, err)
	assert.True(t, got.IsSet("receivers::otlp"))
	assert.True(t, got.IsSet("receivers::filelog/app-logs"))
	assert.True(t, got.IsSet("exporters::nop"))
	assert.True(t, got.IsSet("exporters::debug/console"))
	assert.True(t, got.IsSet("service::pipelines::traces"))
	assert.True(t, got.IsSet("service::pipelines::logs/main"))
	assert.Equal(t, []any{"health_check"}, got.Get("service::extensions"))
}

func TestApplyFailsOnAComponentBothDefine(t *testing.T) {
	conf := confmap.NewFromStringMap(map[string]any{
		Key:         unitSection(t, unitYAML),
		"receivers": map[string]any{"filelog/app-logs": map[string]any{}},
	})

	_, err := Apply(t.Context(), conf, t.TempDir(), &recordingLogger{})

	require.ErrorContains(t, err, `receivers "filelog/app-logs" is defined by the unit and by the configuration around it`)
}

func TestApplyFailsOnAPipelineBothDefine(t *testing.T) {
	conf := confmap.NewFromStringMap(map[string]any{
		Key: unitSection(t, unitYAML),
		"service": map[string]any{
			"pipelines": map[string]any{"logs/main": map[string]any{}},
		},
	})

	_, err := Apply(t.Context(), conf, t.TempDir(), &recordingLogger{})

	require.ErrorContains(t, err, `pipeline "logs/main" is defined by the unit and by the configuration around it`)
}

func TestMergeJoinsExtensionsOnceEach(t *testing.T) {
	base := map[string]any{"service": map[string]any{"extensions": []any{"health_check", "pprof"}}}
	unit := map[string]any{"service": map[string]any{"extensions": []any{"pprof", "zpages"}}}

	got, err := merge(base, unit)

	require.NoError(t, err)
	assert.Equal(t, []any{"health_check", "pprof", "zpages"}, got["service"].(map[string]any)["extensions"])
}

func TestMergeFailsOnAServiceSettingBothDefine(t *testing.T) {
	base := map[string]any{"service": map[string]any{"telemetry": map[string]any{"logs": map[string]any{}}}}
	unit := map[string]any{"service": map[string]any{"telemetry": map[string]any{"metrics": map[string]any{}}}}

	_, err := merge(base, unit)

	require.ErrorContains(t, err, `service "telemetry" is set by the unit and by the configuration around it`)
}

func TestMergeDoesNotChangeItsArguments(t *testing.T) {
	base := map[string]any{"receivers": map[string]any{"otlp": map[string]any{}}}
	unit := map[string]any{"receivers": map[string]any{"nop": map[string]any{}}}

	_, err := merge(base, unit)

	require.NoError(t, err)
	assert.Len(t, base["receivers"], 1)
	assert.Len(t, unit["receivers"], 1)
}
