package mcptool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vasilistotskas/grooveshop-agent-gateway/internal/obs"
)

// The tool result is JSON an agent can read field by field, Greek
// unescaped.
func TestToolErrorRendersAsJSON(t *testing.T) {
	err := &ToolError{Code: "insufficient_stock", Detail: "Μόνο 2 <διαθέσιμα>",
		Hint: "explain"}

	assert.JSONEq(t, `{"code":"insufficient_stock",`+
		`"detail":"Μόνο 2 <διαθέσιμα>","hint":"explain"}`, err.Error())
	assert.Contains(t, err.Error(), "Μόνο 2 <διαθέσιμα>")
}

// output is a log destination the SDK's handler goroutines and the test
// may share.
type output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

// lines decodes every JSON line written so far.
func (o *output) lines(t *testing.T) (string, []map[string]any) {
	t.Helper()
	o.mu.Lock()
	raw := o.buf.String()
	o.mu.Unlock()
	var out []map[string]any
	for line := range strings.Lines(raw) {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m))
		out = append(out, m)
	}
	return raw, out
}

const (
	argumentValue = "argument-value-7f3a"
	resultValue   = "result-value-9c1e"
)

type secretIn struct {
	Secret string `json:"secret"`
}

type secretOut struct {
	Echo string `json:"echo"`
}

// serve registers tools on a server, connects a client to it, and
// returns the client session.
func serve(t *testing.T, register func(*mcp.Server)) *mcp.ClientSession {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	register(srv)
	serverT, clientT := mcp.NewInMemoryTransports()
	_, err := srv.Connect(t.Context(), serverT, nil)
	require.NoError(t, err)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).
		Connect(t.Context(), clientT, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// toolCalls is gateway_tool_calls_total by "server tool outcome".
func toolCalls(t *testing.T, m *obs.Metrics) map[string]float64 {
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

// Every call is one info line with exactly the server, the tool, the
// outcome (ok, the ToolError's code, or error) and the duration; the
// arguments and the result appear nowhere in what is logged. Each is
// counted too, a code the store gave as refused: the counter's values
// are the gateway's own.
func TestAddLogsAndCountsOneLinePerCall(t *testing.T) {
	out := &output{}
	metrics := obs.NewMetrics()
	rec := Recorder{Server: ServerAdmin,
		Log: slog.New(slog.NewJSONHandler(out, nil)), Metrics: metrics}
	failures := map[string]error{
		"works":   nil,
		"refuses": &ToolError{Code: CodeNotGranted, Hint: "re-link"},
		"store":   &ToolError{Code: "insufficient_stock", Hint: "explain"},
		"breaks":  errors.New("boom"),
	}
	session := serve(t, func(srv *mcp.Server) {
		for name, failure := range failures {
			Add(srv, rec, &mcp.Tool{Name: name,
				Annotations: ReadOnly(name)}, func(
				_ context.Context, _ *mcp.CallToolRequest, in secretIn,
			) (*mcp.CallToolResult, secretOut, error) {
				return nil, secretOut{Echo: resultValue + in.Secret}, failure
			})
		}
	})

	for _, name := range []string{"works", "refuses", "store", "breaks"} {
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: name, Arguments: map[string]any{"secret": argumentValue},
		})
		require.NoError(t, err)
		if name == "works" {
			require.False(t, res.IsError)
		}
	}

	assert.Equal(t, map[string]float64{
		"mcp_admin works ok":                  1,
		"mcp_admin refuses " + CodeNotGranted: 1,
		"mcp_admin store refused":             1,
		"mcp_admin breaks error":              1,
	}, toolCalls(t, metrics))
	raw, lines := out.lines(t)
	require.Len(t, lines, 4)
	for i, want := range []struct{ tool, outcome string }{
		{"works", "ok"}, {"refuses", CodeNotGranted},
		{"store", "insufficient_stock"}, {"breaks", "error"},
	} {
		line := lines[i]
		assert.Equal(t, []string{
			"duration_ms", "level", "msg", "outcome", "server", "time", "tool",
		}, slices.Sorted(maps.Keys(line)))
		assert.Equal(t, "tool call", line["msg"])
		assert.Equal(t, "INFO", line["level"])
		assert.Equal(t, ServerAdmin, line["server"])
		assert.Equal(t, want.tool, line["tool"])
		assert.Equal(t, want.outcome, line["outcome"])
	}
	assert.NotContains(t, raw, argumentValue)
	assert.NotContains(t, raw, resultValue)
}

// A panicking handler is answered as unavailable, logged with its stack
// and the outcome panic, and the process lives on: the SDK runs a
// handler on a goroutine no recover covers.
func TestAddRecoversAPanickingHandler(t *testing.T) {
	out := &output{}
	metrics := obs.NewMetrics()
	rec := Recorder{Server: ServerMCP,
		Log: slog.New(slog.NewJSONHandler(out, nil)), Metrics: metrics}
	session := serve(t, func(srv *mcp.Server) {
		Add(srv, rec, &mcp.Tool{Name: "explodes",
			Annotations: ReadOnly("Explodes")}, func(
			context.Context, *mcp.CallToolRequest, secretIn,
		) (*mcp.CallToolResult, secretOut, error) {
			var nothing *secretOut
			return nil, *nothing, nil
		})
	})

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "explodes", Arguments: map[string]any{"secret": argumentValue},
	})

	require.NoError(t, err)
	require.True(t, res.IsError)
	var answered ToolError
	require.NoError(t, json.Unmarshal(
		[]byte(res.Content[0].(*mcp.TextContent).Text), &answered))
	assert.Equal(t, CodeUnavailable, answered.Code)
	assert.Equal(t, UnavailableRetryAfter, answered.RetryAfter)
	assert.NotContains(t, answered.Hint, "nil pointer")

	raw, lines := out.lines(t)
	require.Len(t, lines, 2)
	assert.Equal(t, "panic recovered", lines[0]["msg"])
	assert.Equal(t, "mcp tool explodes", lines[0]["op"])
	assert.Contains(t, lines[0]["stack"], "mcptool")
	assert.Equal(t, "tool call", lines[1]["msg"])
	assert.Equal(t, OutcomePanic, lines[1]["outcome"])
	assert.NotContains(t, raw, argumentValue)
	assert.Equal(t, map[string]float64{"mcp explodes panic": 1},
		toolCalls(t, metrics))
}

// A tool whose result is a pointer is refused when it is registered:
// with the output schema Add gives it, the SDK would send a nil one as
// null, which the schema does not allow.
func TestAddRefusesAPointerResult(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	rec := Recorder{Server: ServerMCP, Log: slog.New(slog.DiscardHandler)}
	assert.PanicsWithValue(t, "mcptool: tool pointed: its result type "+
		"*mcptool.secretOut is a pointer; return the struct itself",
		func() {
			Add(srv, rec, &mcp.Tool{Name: "pointed",
				Annotations: ReadOnly("Pointed")}, func(
				context.Context, *mcp.CallToolRequest, secretIn,
			) (*mcp.CallToolResult, *secretOut, error) {
				return nil, nil, nil
			})
		})
}

// A list in a result is an array and never null in its output schema,
// wherever it sits: a member, an element's member, a map's value.
func TestOutputSchemaDeclaresNoNullableList(t *testing.T) {
	type row struct {
		Tags []string `json:"tags"`
	}
	type result struct {
		Rows   []row               `json:"rows"`
		ByName map[string][]string `json:"byName"`
	}
	raw, err := json.Marshal(OutputSchema(reflect.TypeFor[result]()))
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"null"`)
	assert.Equal(t, 3, strings.Count(string(raw), `"type":"array"`),
		"%s", raw)
}

// A client checks a result against the tool list it holds, which may be a
// release behind: a member it does not know, at any depth, is not an
// error. What it does know is still checked.
func TestOutputSchemaAllowsAMemberItDoesNotKnow(t *testing.T) {
	type row struct {
		Name string `json:"name"`
	}
	type result struct {
		Rows   []row          `json:"rows"`
		Byname map[string]row `json:"byName"`
	}
	resolved, err := OutputSchema(reflect.TypeFor[result]()).Resolve(nil)
	require.NoError(t, err)
	check := func(doc string) error {
		var v map[string]any
		require.NoError(t, json.Unmarshal([]byte(doc), &v))
		return resolved.Validate(v)
	}

	assert.NoError(t, check(`{"added":1,"rows":[{"name":"a","added":1}],`+
		`"byName":{"k":{"name":"b","added":1}}}`))
	require.Error(t, check(`{"rows":[{"name":7}],"byName":{}}`))
	assert.Error(t, check(`{"rows":[],"byName":{"k":{"name":7}}}`))
}

// Every Code constant is counted as itself: a code added to the list
// above gatewayCodes and not to it would be counted as refused.
func TestEveryGatewayCodeIsCountedAsItself(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "mcptool.go", nil, 0)
	require.NoError(t, err)
	var codes []string
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if strings.HasPrefix(name.Name, "Code") {
				lit := spec.Values[i].(*ast.BasicLit)
				code, err := strconv.Unquote(lit.Value)
				require.NoError(t, err)
				codes = append(codes, code)
			}
		}
		return true
	})

	require.NotEmpty(t, codes)
	assert.ElementsMatch(t, codes, gatewayCodes)
	for _, code := range codes {
		assert.Equal(t, code, counted(code))
	}
}

// A refusal with problems names each one's code and path in its log line,
// so a refused write is explained from the log, and never its message or
// detail, which can carry the text the model wrote; a path segment that
// is not an identifier is "…". Past maxLoggedProblems the rest are
// counted.
func TestARefusalLogsItsProblemsCodesAndPaths(t *testing.T) {
	out := &output{}
	rec := Recorder{Server: ServerBuilderAssistant,
		Log: slog.New(slog.NewJSONHandler(out, nil))}
	problems := []Problem{
		{Path: "/i18n/fr/hero/heading", Code: "unknown_locale",
			Message: "secret words", Detail: MarkUntrusted("model", argumentValue)},
		{Page: "page:about", Path: "/sections/hero/settings/heading",
			Code: "invalid_settings"},
	}
	prose := "/texts/" + strings.Repeat("Καλώς ήρθατε στις εκπτώσεις ", 10)
	problems = append(problems, Problem{Path: prose,
		Code: "untranslatable_setting"})
	for range maxLoggedProblems - 1 {
		problems = append(problems, Problem{Path: "/x", Code: "required"})
	}
	session := serve(t, func(srv *mcp.Server) {
		Add(srv, rec, &mcp.Tool{Name: "set_texts",
			Annotations: ReadOnly("Set texts")}, func(
			context.Context, *mcp.CallToolRequest, secretIn,
		) (*mcp.CallToolResult, secretOut, error) {
			return nil, secretOut{}, &ToolError{Code: CodeInvalid,
				Problems: problems, Hint: "fix them"}
		})
	})

	_, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "set_texts", Arguments: map[string]any{"secret": "x"},
	})
	require.NoError(t, err)

	raw, lines := out.lines(t)
	require.Len(t, lines, 1)
	logged := lines[0]["problems"].([]any)
	require.Len(t, logged, maxLoggedProblems+1)
	assert.Equal(t, "unknown_locale /i18n/fr/hero/heading", logged[0])
	assert.Equal(t,
		"invalid_settings page:about /sections/hero/settings/heading", logged[1])
	assert.Equal(t, "untranslatable_setting /texts/…", logged[2],
		"a segment that is not an identifier is never logged")
	assert.Equal(t, "and 2 more", logged[maxLoggedProblems])
	assert.NotContains(t, raw, "secret words")
	assert.NotContains(t, raw, argumentValue)
}

type lineIn struct {
	Name string `json:"name"`
	Qty  int    `json:"qty"`
}

type refusedIn struct {
	Page  string            `json:"page"`
	Lines []lineIn          `json:"lines,omitempty"`
	Tags  map[string]string `json:"tags,omitempty"`
}

// refusedText is the text the SDK answers a call to a tool taking
// refusedIn with, for arguments.
func refusedText(t *testing.T, arguments map[string]any) string {
	t.Helper()
	session := serve(t, func(srv *mcp.Server) {
		Add(srv, Recorder{Server: ServerChat,
			Log: slog.New(slog.DiscardHandler)},
			&mcp.Tool{Name: "add_lines", Annotations: ReadOnly("Add lines")},
			func(context.Context, *mcp.CallToolRequest, refusedIn,
			) (*mcp.CallToolResult, secretOut, error) {
				return nil, secretOut{}, nil
			})
	})
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "add_lines", Arguments: arguments})
	require.NoError(t, err)
	require.True(t, res.IsError)
	return res.Content[0].(*mcp.TextContent).Text
}

// A call the SDK refuses for its arguments logs one warning with the
// validator's keyword and the schema's path (a missing or an unexpected
// property as the path's last segment, a key that is not an identifier as
// "…"), and never a value the validator quoted; and it is counted as
// invalid. The text is the SDK's own, so the test breaks when it changes.
func TestRefusedLogsAndCountsAnSDKRefusal(t *testing.T) {
	prose := "Καλώς ήρθατε στις εκπτώσεις"
	for name, c := range map[string]struct {
		arguments map[string]any
		problems  []string
	}{
		"a missing property": {map[string]any{},
			[]string{"required root/page"}},
		"a value of the wrong type": {
			map[string]any{"page": argumentValue, "lines": []any{
				map[string]any{"name": "n", "qty": argumentValue}}},
			[]string{"type /properties/lines/items/properties/qty"}},
		"a value of the wrong type in a map": {
			map[string]any{"page": "p",
				"tags": map[string]any{prose: 1}},
			[]string{"type /properties/tags/additionalProperties"}},
		"an unexpected property, named by the model": {
			map[string]any{"page": "p", "text": argumentValue},
			[]string{"additionalProperties root/…"}},
		"an unexpected property shaped like an identifier": {
			map[string]any{"page": "p", "6912345678": argumentValue},
			[]string{"additionalProperties root/…"}},
		"an unexpected property that is prose": {
			map[string]any{"page": "p", prose: argumentValue},
			[]string{"additionalProperties root/…"}},
		"an unexpected property that is an email address": {
			map[string]any{"page": "p", "alice@example.com": argumentValue},
			[]string{"additionalProperties root/…"}},
	} {
		t.Run(name, func(t *testing.T) {
			text := refusedText(t, c.arguments)
			out := &output{}
			metrics := obs.NewMetrics()
			rec := Recorder{Server: ServerBuilderAssistant,
				Log: slog.New(slog.NewJSONHandler(out, nil)), Metrics: metrics}

			require.True(t, rec.Refused(t.Context(), "add_lines", text))

			raw, lines := out.lines(t)
			require.Len(t, lines, 1)
			assert.Equal(t, []string{"level", "msg", "outcome", "problems",
				"server", "time", "tool"}, slices.Sorted(maps.Keys(lines[0])))
			assert.Equal(t, "WARN", lines[0]["level"])
			assert.Equal(t, "tool call arguments refused", lines[0]["msg"])
			assert.Equal(t, ServerBuilderAssistant, lines[0]["server"])
			assert.Equal(t, "add_lines", lines[0]["tool"])
			assert.Equal(t, CodeInvalid, lines[0]["outcome"])
			assert.Equal(t, c.problems, anyStrings(lines[0]["problems"]))
			assert.NotContains(t, raw, argumentValue)
			assert.NotContains(t, raw, prose)
			assert.NotContains(t, raw, "alice@example.com")
			assert.NotContains(t, raw, "6912345678")
			assert.Equal(t, map[string]float64{
				"builder_assistant add_lines invalid": 1,
			}, toolCalls(t, metrics))
		})
	}
}

// What is not the SDK's refusal of arguments, a handler's own failure
// included, is left to the handler's own line: nothing is logged or
// counted twice.
func TestRefusedLeavesAHandlersFailureAlone(t *testing.T) {
	out := &output{}
	metrics := obs.NewMetrics()
	rec := Recorder{Server: ServerChat,
		Log: slog.New(slog.NewJSONHandler(out, nil)), Metrics: metrics}
	failure := (&ToolError{Code: CodeInvalid, Hint: "fix it"}).Error()

	assert.False(t, rec.Refused(t.Context(), "add_lines", failure))
	assert.False(t, rec.Refused(t.Context(), "add_lines", ""))

	assert.Empty(t, out.buf.String())
	assert.Empty(t, toolCalls(t, metrics))
}

// anyStrings is a decoded JSON array of strings.
func anyStrings(v any) []string {
	var out []string
	for _, s := range v.([]any) {
		out = append(out, s.(string))
	}
	return out
}

// refusingOut is a result that carries its refusal itself.
type refusingOut struct {
	Why string `json:"why"`
}

func (o refusingOut) RefusedAs() string { return o.Why }

// A refusal answered with a result and not with a tool error (UCP's) is
// logged and counted by its code, never as ok, and one that carries none
// is a call that was done.
func TestAddRecordsARefusalItsResultCarries(t *testing.T) {
	out := &output{}
	metrics := obs.NewMetrics()
	rec := Recorder{Server: ServerMCP,
		Log: slog.New(slog.NewJSONHandler(out, nil)), Metrics: metrics}
	codes := []string{"", CodeOutOfStock, "cart_line_limit"}
	session := serve(t, func(srv *mcp.Server) {
		for i, code := range codes {
			name := fmt.Sprintf("tool%d", i)
			Add(srv, rec, &mcp.Tool{Name: name, Annotations: ReadOnly(name)},
				func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (
					*mcp.CallToolResult, refusingOut, error,
				) {
					return nil, refusingOut{Why: code}, nil
				})
		}
	})
	for i := range codes {
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: fmt.Sprintf("tool%d", i), Arguments: map[string]any{},
		})
		require.NoError(t, err)
		assert.False(t, res.IsError)
	}

	assert.Equal(t, map[string]float64{
		"mcp tool0 ok":                1,
		"mcp tool1 " + CodeOutOfStock: 1,
		"mcp tool2 refused":           1,
	}, toolCalls(t, metrics))
	_, lines := out.lines(t)
	require.Len(t, lines, len(codes))
	for i, want := range []string{"ok", CodeOutOfStock, "cart_line_limit"} {
		assert.Equal(t, want, lines[i]["outcome"])
	}
}
