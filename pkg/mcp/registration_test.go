// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package mcp

import (
	"bytes"
	"encoding/json"
	"flag"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus-mcp/pkg/mcp/mcptest"
)

var update = flag.Bool("update", false, "rewrite golden files under testdata")

const schemaGoldenDir = "testdata/schemas"

// getToolNames returns the names of all tools in a toolset map.
// The returned slice is sorted for consistent comparison in tests.
// This is a test helper function.
func getToolNames(toolset map[string]toolRegistration) []string {
	names := make([]string, 0, len(toolset))
	for name := range toolset {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestGetToolset(t *testing.T) {
	t.Run("all tools loads entire prometheus toolset", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools:          []string{"all"},
			tsdbAdminToolsEnabled: true,
			logger:                slog.Default(),
		}

		toolset := getToolset(cfg)
		names := getToolNames(toolset)

		// Verify the returned toolset exactly matches the prometheus toolset.
		expectedNames := getToolNames(prometheusToolset)
		require.ElementsMatch(t, expectedNames, names, "toolset should contain exactly the prometheus toolset")
	})

	t.Run("tsdb admin tools load only when enabled", func(t *testing.T) {
		for name, tc := range map[string]struct {
			cfg       toolsetConfig
			wantAdmin bool
		}{
			"all":                {toolsetConfig{enabledTools: []string{"all"}}, false},
			"named":              {toolsetConfig{enabledTools: PrometheusTsdbAdminTools}, false},
			"prometheus backend": {toolsetConfig{enabledTools: []string{"all"}, prometheusBackend: "prometheus"}, false},
			"named and enabled":  {toolsetConfig{enabledTools: PrometheusTsdbAdminTools, tsdbAdminToolsEnabled: true}, true},
		} {
			toolset := getToolset(tc.cfg)
			for _, adminTool := range PrometheusTsdbAdminTools {
				_, ok := toolset[adminTool]
				require.Equalf(t, tc.wantAdmin, ok, "variant %s: %s", name, adminTool)
			}
		}
	})

	t.Run("core tools loads only core subset", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools: []string{"core"},
			logger:       slog.Default(),
		}

		toolset := getToolset(cfg)
		names := getToolNames(toolset)

		// Should contain exactly the core tools.
		for _, coreTool := range CoreTools {
			require.Contains(t, names, coreTool, "expected core tool %q to be present", coreTool)
		}

		// Should NOT contain non-core tools.
		require.NotContains(t, names, "config")
		require.NotContains(t, names, "quit")

		require.Len(t, toolset, len(CoreTools))
	})

	t.Run("custom tool list includes core plus specified tools", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools: []string{"alertmanagers", "config"},
			logger:       slog.Default(),
		}

		toolset := getToolset(cfg)
		names := getToolNames(toolset)

		// Should contain core tools.
		for _, coreTool := range CoreTools {
			require.Contains(t, names, coreTool, "expected core tool %q to be present", coreTool)
		}

		// Should contain the specified additional tools.
		require.Contains(t, names, "alertmanagers")
		require.Contains(t, names, "config")

		// Should NOT contain other non-core tools not in the list.
		require.NotContains(t, names, "reload")
		require.NotContains(t, names, "quit")
	})

	t.Run("invalid tool names are ignored with warning", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools: []string{"nonexistent_tool", "alertmanagers"},
			logger:       slog.Default(),
		}

		toolset := getToolset(cfg)
		names := getToolNames(toolset)

		// Should still have core tools and valid specified tools.
		require.Contains(t, names, "alertmanagers")
		for _, coreTool := range CoreTools {
			require.Contains(t, names, coreTool)
		}

		// Invalid tool should not be present.
		require.NotContains(t, names, "nonexistent_tool")
	})

	t.Run("thanos backend overrides toolset with thanos-specific tools", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools:          []string{"all"}, // This would normally load prometheus
			prometheusBackend:     "thanos",
			tsdbAdminToolsEnabled: true, // Thanos prunes the admin tools regardless
			logger:                slog.Default(),
		}

		toolset := getToolset(cfg)
		names := getToolNames(toolset)

		// Thanos-specific tool should be present.
		require.Contains(t, names, "list_stores")

		// Prometheus-only tools should NOT be present.
		for _, tool := range thanosRemovedTools {
			require.NotContains(t, names, tool)
		}

		// Shared tools should still be present.
		require.Contains(t, names, "query")
		require.Contains(t, names, "range_query")
		require.Contains(t, names, "docs_search")

		// Should have exactly the thanos toolset size.
		require.Len(t, toolset, len(thanosToolset))
	})

	t.Run("prometheus backend explicitly loads full prometheus toolset", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools:          []string{"core"}, // Would normally just load core
			prometheusBackend:     "prometheus",
			tsdbAdminToolsEnabled: true,
			logger:                slog.Default(),
		}

		toolset := getToolset(cfg)
		names := getToolNames(toolset)

		// Backend override should give us all prometheus tools.
		require.Contains(t, names, "alertmanagers")
		require.Contains(t, names, "config")
		require.Contains(t, names, "reload")
		require.Len(t, toolset, len(prometheusToolset))
	})

	t.Run("unknown backend keeps existing toolset with warning", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools:      []string{"alertmanagers"},
			prometheusBackend: "super-awesome-tsdb", // Unknown backend
			logger:            slog.Default(),
		}

		toolset := getToolset(cfg)
		names := getToolNames(toolset)

		// Should keep the custom toolset (core + alertmanagers).
		require.Contains(t, names, "alertmanagers")
		for _, coreTool := range CoreTools {
			require.Contains(t, names, coreTool)
		}

		// Should NOT have thanos-specific tools.
		require.NotContains(t, names, "list_stores")
	})

	t.Run("empty enabled tools loads only core", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools: []string{},
			logger:       slog.Default(),
		}

		toolset := getToolset(cfg)
		names := getToolNames(toolset)

		// Should contain exactly core tools.
		for _, coreTool := range CoreTools {
			require.Contains(t, names, coreTool)
		}
		require.Len(t, toolset, len(CoreTools))
	})

	t.Run("duplicate tools in enabled list are deduplicated", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools: []string{"query", "query", "alertmanagers", "alertmanagers"},
			logger:       slog.Default(),
		}

		toolset := getToolset(cfg)
		names := getToolNames(toolset)

		// Count occurrences of each tool.
		counts := make(map[string]int)
		for _, name := range names {
			counts[name]++
		}

		// No duplicates should exist.
		for name, count := range counts {
			require.Equal(t, 1, count, "tool %s should appear exactly once", name)
		}
	})

	t.Run("case insensitive backend matching", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools:      []string{"core"},
			prometheusBackend: "THANOS",
			logger:            slog.Default(),
		}

		toolset := getToolset(cfg)
		names := getToolNames(toolset)

		require.Contains(t, names, "list_stores")
		require.NotContains(t, names, "alertmanagers")
	})

	t.Run("nil logger uses default", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools: []string{"core"},
			logger:       nil,
		}

		require.NotPanics(t, func() {
			toolset := getToolset(cfg)
			require.NotNil(t, toolset)
			require.Len(t, toolset, len(CoreTools))
		})
	})

	t.Run("mixed case backend prometheus", func(t *testing.T) {
		cfg := toolsetConfig{
			enabledTools:          []string{"core"},
			prometheusBackend:     "Prometheus", // Mixed case
			tsdbAdminToolsEnabled: true,
			logger:                slog.Default(),
		}

		toolset := getToolset(cfg)

		require.Len(t, toolset, len(prometheusToolset))
	})
}

// TestToolsetContents verifies the actual contents of the toolsets.
func TestToolsetContents(t *testing.T) {
	t.Run("thanosToolset excludes prometheus-only tools", func(t *testing.T) {
		prometheusOnly := []string{
			"alertmanagers",
			"config",
			"targets_metadata",
			"wal_replay_status",
			"reload",
			"quit",
		}

		for _, tool := range prometheusOnly {
			_, exists := thanosToolset[tool]
			require.False(t, exists, "thanos toolset should not contain %s", tool)
		}
	})

	t.Run("thanosToolset includes thanos-specific tools", func(t *testing.T) {
		_, exists := thanosToolset["list_stores"]
		require.True(t, exists, "thanos toolset should contain list_stores")
	})

	t.Run("all core tools exist in prometheusToolset", func(t *testing.T) {
		for _, coreTool := range CoreTools {
			_, exists := prometheusToolset[coreTool]
			require.True(t, exists, "core tool %s should exist in prometheusToolset", coreTool)
		}
	})

	t.Run("all TSDB admin tools exist in prometheusToolset", func(t *testing.T) {
		for _, adminTool := range PrometheusTsdbAdminTools {
			_, exists := prometheusToolset[adminTool]
			require.True(t, exists, "TSDB admin tool %s should exist in prometheusToolset", adminTool)
		}
	})
}

// TestToolInputSchemas verifies that every tool's input schema matches its
// golden file at testdata/schemas/<tool>.json. The schemas come from ListTools
// on an in-memory MCP server. Run `make update-golden` to regenerate the
// golden files after changing a tool's input.
func TestToolInputSchemas(t *testing.T) {
	container := newTestContainer(nil)

	toolsets := map[string]map[string]toolRegistration{
		"prometheus": prometheusToolset,
		"thanos":     thanosToolset,
	}

	if *update {
		require.NoError(t, os.MkdirAll(schemaGoldenDir, 0o755))
	}

	for tsName, toolset := range toolsets {
		t.Run(tsName, func(t *testing.T) {
			ts := mcptest.NewTestServer(t)

			for _, reg := range toolset {
				reg.register(ts.Server, container)
			}

			result, err := ts.ListTools(ts.Context())
			require.NoError(t, err, "ListTools failed")
			require.Len(t, result.Tools, len(toolset), "registered tool count mismatch")

			for _, tool := range result.Tools {
				got := marshalGoldenSchema(t, tool.InputSchema)
				path := filepath.Join(schemaGoldenDir, tool.Name+".json")

				if *update {
					require.NoError(t, os.WriteFile(path, got, 0o644))
					continue
				}

				want, err := os.ReadFile(path)
				require.NoErrorf(t, err, "%s/%s: reading golden file; regenerate with `make update-golden`", tsName, tool.Name)
				require.Equalf(t, string(want), string(got), "%s/%s: input schema differs from %s; regenerate with `make update-golden`", tsName, tool.Name, path)
			}
		})
	}

	entries, err := os.ReadDir(schemaGoldenDir)
	require.NoError(t, err)
	for _, entry := range entries {
		name := strings.TrimSuffix(entry.Name(), ".json")
		_, inPrometheus := prometheusToolset[name]
		_, inThanos := thanosToolset[name]
		require.Truef(t, inPrometheus || inThanos, "%s/%s matches no registered tool; delete it", schemaGoldenDir, entry.Name())
	}
}

// marshalGoldenSchema renders schema as indented JSON with sorted keys and a
// trailing newline. HTML escaping is off so descriptions stay readable.
func marshalGoldenSchema(t *testing.T, schema any) []byte {
	t.Helper()

	data, err := json.Marshal(schema)
	require.NoError(t, err)

	var generic any
	require.NoError(t, json.Unmarshal(data, &generic))

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	require.NoError(t, enc.Encode(generic))
	return buf.Bytes()
}
