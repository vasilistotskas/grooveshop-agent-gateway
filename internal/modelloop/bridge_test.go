package modelloop

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/mcptool"
	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
)

const argumentValue = "argument-value-7f3a"

type sectionIn struct {
	Page    string `json:"page"`
	Heading string `json:"heading,omitempty"`
}

type sectionOut struct {
	Added bool `json:"added"`
}

// toolCallCounts is gateway_tool_calls_total by "server tool outcome".
func toolCallCounts(t *testing.T, m *obs.Metrics) map[string]float64 {
	t.Helper()
	families, err := m.Registry.Gather()
	require.NoError(t, err)
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "gateway_tool_calls_total" {
			continue
		}
		for _, metric := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range metric.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			out[labels["server"]+" "+labels["tool"]+" "+
				labels["outcome"]] = metric.GetCounter().GetValue()
		}
	}
	return out
}

// A tool call the SDK refuses for its arguments never reaches the
// handler, which would have logged and counted it, so the bridge does:
// one warning, with the failing schema path and keyword and none of the
// values, and one count as invalid. The model still reads the refusal.
// A call that runs logs and counts its own line, once.
func TestCallLogsAndCountsAToolCallTheSDKRefuses(t *testing.T) {
	logged := &bytes.Buffer{}
	log := slog.New(slog.NewJSONHandler(logged, nil))
	metrics := obs.NewMetrics()
	rec := mcptool.Recorder{Server: mcptool.ServerBuilderAssistant,
		Log: log, Metrics: metrics}
	server := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	mcptool.Add(server, rec, &mcp.Tool{Name: "add_section",
		Annotations: mcptool.Adds("Add section")}, func(
		context.Context, *mcp.CallToolRequest, sectionIn,
	) (*mcp.CallToolResult, sectionOut, error) {
		return nil, sectionOut{Added: true}, nil
	})
	br, err := Connect(t.Context(), server, "test", rec)
	require.NoError(t, err)
	t.Cleanup(br.Close)
	_, err = br.Tools(t.Context(), func(string) bool { return true })
	require.NoError(t, err)

	refused, err := br.Call(t.Context(), "add_section", map[string]any{
		"page": []any{argumentValue}})

	require.NoError(t, err)
	assert.True(t, refused.Failed)
	assert.True(t, strings.HasPrefix(refused.Text, "ERROR: "), refused.Text)
	assert.Contains(t, refused.Text, argumentValue,
		"the model reads what it sent")
	var line map[string]any
	require.NoError(t, json.Unmarshal(logged.Bytes(), &line), logged.String())
	assert.Equal(t, "WARN", line["level"])
	assert.Equal(t, "tool call arguments refused", line["msg"])
	assert.Equal(t, mcptool.ServerBuilderAssistant, line[mcptool.KeyServer])
	assert.Equal(t, "add_section", line["tool"])
	assert.Equal(t, []any{"type /properties/page"}, line["problems"])
	assert.NotContains(t, logged.String(), argumentValue)
	assert.Equal(t, map[string]float64{
		"builder_assistant add_section invalid": 1,
	}, toolCallCounts(t, metrics))

	logged.Reset()
	ran, err := br.Call(t.Context(), "add_section",
		map[string]any{"page": "about"})

	require.NoError(t, err)
	assert.False(t, ran.Failed)
	assert.Equal(t, 1, strings.Count(logged.String(), "\n"), logged.String())
	assert.Contains(t, logged.String(), `"msg":"tool call"`)
	assert.Equal(t, map[string]float64{
		"builder_assistant add_section invalid": 1,
		"builder_assistant add_section ok":      1,
	}, toolCallCounts(t, metrics))
}
