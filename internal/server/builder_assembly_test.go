package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func assemblyTestFields() []builderFieldData {
	return []builderFieldData{
		{
			Pack: "coding", Key: "task", Label: "Task", Type: builderFieldTypeText,
			Fragment: "Task: {{value}}\n", Default: json.RawMessage(`"default task"`), Enabled: true,
		},
		{
			Pack: "coding", Key: "mode", Label: "Mode", Type: builderOptionTypeSelect,
			Options: []builderOption{
				{Value: "implement", Label: "Implementation", Fragment: "Implement exactly.\n"},
				{Value: "review", Label: "Review"},
			},
			Fragment: "Mode: {{label}}\n", Enabled: true,
		},
		{
			Pack: "coding", Key: "constraints", Label: "Constraints", Type: builderOptionTypeChips,
			Options: []builderOption{
				{Value: "tests", Label: "Tests", Fragment: "write tests"},
				{Value: "types", Label: "Types"},
				{Value: "security", Label: "Security review"},
			},
			Fragment: "Constraints: {{items}}.\n", Enabled: true,
		},
		{
			Pack: "coding", Key: "count", Label: "Count", Type: builderFieldTypeNumber,
			Fragment: "Count: {{value}}\n", Default: json.RawMessage(`2`), Enabled: true,
		},
		{
			Pack: "coding", Key: "strict", Label: "Strict", Type: builderFieldTypeToggle,
			Fragment: "Do not weaken verification.\n", Enabled: true,
		},
		{
			Pack: "ops", Key: "foreign", Label: "Foreign", Type: builderFieldTypeText,
			Fragment: "{{value}}", Enabled: true,
		},
		{
			Pack: "coding", Key: "disabled", Label: "Disabled", Type: builderFieldTypeText,
			Fragment: "{{value}}", Enabled: false,
		},
	}
}

func TestAssembleBuilderDataExactMatrix(t *testing.T) {
	fields := assemblyTestFields()
	skeleton := "Start\n{{field:mode}}--{{field:mode}}\n{{field:task}}{{#left-alone}}{{field:constraints}}{{field:count}}{{field:strict}}End"
	// '{{#left-alone}}' is not a field placeholder, so skeleton validation
	// rejects it. Use a literal non-placeholder brace shape instead.
	skeleton = strings.Replace(skeleton, "{{#left-alone}}", "{not-a-token}", 1)
	text, err := assembleBuilderData("coding", skeleton, map[string]any{}, map[string]any{
		"mode":        "review",
		"task":        "literal {{label}} input",
		"constraints": []any{"security", "tests"},
		"count":       json.Number("1e3"),
		"strict":      true,
	}, fields)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	want := "Start\nMode: Review\n--Mode: Review\n\nTask: literal {{label}} input\n{not-a-token}Constraints: write tests, Security review.\nCount: 1000\nDo not weaken verification.\nEnd"
	if text != want {
		t.Fatalf("exact output mismatch\nwant: %q\n got: %q", want, text)
	}
}

func TestAssembleBuilderDataPrecedenceAndEmptyValues(t *testing.T) {
	fields := assemblyTestFields()
	skeleton := "{{field:task}}|{{field:count}}|{{field:strict}}"
	saved := map[string]any{"task": "template task", "strict": true}
	text, err := assembleBuilderData("coding", skeleton, saved, map[string]any{}, fields)
	if err != nil {
		t.Fatalf("template precedence assemble: %v", err)
	}
	if text != "Task: template task\n|Count: 2\n|Do not weaken verification.\n" {
		t.Fatalf("template precedence = %q", text)
	}
	text, err = assembleBuilderData("coding", skeleton, saved, map[string]any{"task": "input task", "strict": false}, fields)
	if err != nil {
		t.Fatalf("input precedence assemble: %v", err)
	}
	if text != "Task: input task\n|Count: 2\n|" {
		t.Fatalf("input/empty precedence = %q", text)
	}
	text, err = assembleBuilderData("coding", skeleton, map[string]any{}, map[string]any{"task": ""}, fields)
	if err != nil {
		t.Fatalf("empty text assemble: %v", err)
	}
	if text != "|Count: 2\n|" {
		t.Fatalf("empty text output = %q", text)
	}
}

func TestAssembleBuilderDataBoundsRenderedOutput(t *testing.T) {
	fields := []builderFieldData{{
		Pack: "coding", Key: "x", Label: "Large", Type: builderFieldTypeText,
		Fragment: "{{value}}", Enabled: true,
	}}
	value := strings.Repeat("x", 1024)
	skeleton := strings.Repeat("{{field:x}}", 64)
	if len(skeleton) > builderMaxTemplateBytes {
		t.Fatalf("test skeleton unexpectedly too large: %d", len(skeleton))
	}
	text, err := assembleBuilderData("coding", skeleton, nil, map[string]any{"x": value}, fields)
	if err != nil {
		t.Fatalf("64KiB boundary assembly: %v", err)
	}
	if len(text) != builderMaxOutputBytes {
		t.Fatalf("boundary output len = %d", len(text))
	}
	_, err = assembleBuilderData("coding", skeleton+"{{field:x}}", nil, map[string]any{"x": value}, fields)
	if err == nil || !strings.Contains(err.Error(), "rendered assembly too large") {
		t.Fatalf("oversize assembly error = %v", err)
	}
}

func TestAssembleBuilderDataRejectsInvalidReferencesAndValues(t *testing.T) {
	fields := assemblyTestFields()
	cases := []struct {
		name     string
		pack     string
		skeleton string
		saved    map[string]any
		input    map[string]any
	}{
		{"unknown placeholder", "coding", "{{field:missing}}", nil, nil},
		{"disabled placeholder", "coding", "{{field:disabled}}", nil, nil},
		{"cross pack placeholder", "coding", "{{field:foreign}}", nil, nil},
		{"malformed placeholder", "coding", "{{field:task", nil, nil},
		{"unknown input key", "coding", "{{field:task}}", nil, map[string]any{"missing": "x"}},
		{"null input", "coding", "{{field:task}}", nil, map[string]any{"task": nil}},
		{"bad select", "coding", "{{field:mode}}", nil, map[string]any{"mode": "undeclared"}},
		{"duplicate chip", "coding", "{{field:constraints}}", nil, map[string]any{"constraints": []any{"tests", "tests"}}},
		{"bad number", "coding", "{{field:count}}", nil, map[string]any{"count": "3"}},
		{"bad toggle", "coding", "{{field:strict}}", nil, map[string]any{"strict": "true"}},
		{"bad saved value", "coding", "{{field:task}}", map[string]any{"task": nil}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.saved == nil {
				tc.saved = map[string]any{}
			}
			if tc.input == nil {
				tc.input = map[string]any{}
			}
			if _, err := assembleBuilderData(tc.pack, tc.skeleton, tc.saved, tc.input, fields); err == nil {
				t.Fatal("invalid assembly unexpectedly succeeded")
			}
		})
	}
}

func TestAssembleBuilderDataFragmentEdges(t *testing.T) {
	fields := []builderFieldData{
		{
			Pack: "coding", Key: "chips", Label: "Chips", Type: builderOptionTypeChips,
			Options: []builderOption{{Value: "one", Label: "One"}, {Value: "two", Label: "Two", Fragment: "custom {{value}}/{{label}}"}},
			Enabled: true,
		},
		{
			Pack: "coding", Key: "literal", Label: "Literal", Type: builderFieldTypeText,
			Fragment: "{{unknown}} {{value}}", Enabled: true,
		},
		{
			Pack: "coding", Key: "mode", Label: "Mode", Type: builderOptionTypeSelect,
			Options:  []builderOption{{Value: "implement", Label: "Implementation", Fragment: "override {{label}}"}},
			Fragment: "fallback {{label}}", Enabled: true,
		},
	}
	text, err := assembleBuilderData("coding", "{{field:chips}}|{{field:literal}}|{{field:mode}}", map[string]any{}, map[string]any{
		"chips":   []any{"two", "one"},
		"literal": "x",
		"mode":    "implement",
	}, fields)
	if err != nil {
		t.Fatalf("assemble fragment edges: %v", err)
	}
	if text != "One, custom two/Two|{{unknown}} x|override Implementation" {
		t.Fatalf("fragment edge output = %q", text)
	}

	disabled := builderTemplateData{Pack: "coding", Key: "off", Name: "Off", Skeleton: "{{field:mode}}", Enabled: false}
	if _, err := assembleBuilderTemplateData(disabled, map[string]any{}, fields); err == nil {
		t.Fatal("disabled template assembled")
	}
}

func TestAssembleBuilderExplicitEmptyOverridesDefaults(t *testing.T) {
	def := json.RawMessage(`"implement"`)
	numDef := json.RawMessage(`3`)
	toggleDef := json.RawMessage(`true`)
	fields := []builderFieldData{
		{Pack: "coding", Key: "mode", Label: "Mode", Type: "select", Options: []builderOption{{Value: "implement", Label: "Implement"}}, Fragment: "mode", Default: def, Enabled: true},
		{Pack: "coding", Key: "count", Label: "Count", Type: "number", Fragment: "count", Default: numDef, Enabled: true},
		{Pack: "coding", Key: "strict", Label: "Strict", Type: "toggle", Fragment: "strict", Default: toggleDef, Enabled: true},
	}
	text, err := assembleBuilderData("coding", "{{field:mode}}|{{field:count}}|{{field:strict}}", map[string]any{}, map[string]any{
		"mode": "", "count": "", "strict": false,
	}, fields)
	if err != nil {
		t.Fatalf("explicit empty assembly: %v", err)
	}
	if text != "||" {
		t.Fatalf("explicit empty output %q, want empty fragments", text)
	}
}

func TestBuilderAssemblyRejectsOversizeInput(t *testing.T) {
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	admin := f.login("admin", "admin-pass")
	long := strings.Repeat("x", builderMaxJSONBytes)
	res := builderRequest(t, f, http.MethodPost, "/api/prompt-builder/assemble", admin, `{"pack":"coding","skeleton":"x","values":{"task":"`+long+`"}}`)
	if res.status != http.StatusBadRequest || res.code != "builder_assembly_invalid" {
		t.Fatalf("oversize values = %d %s", res.status, res.body[:min(len(res.body), 200)])
	}
	huge := `{"pack":"coding","skeleton":"x","values":{}}` + strings.Repeat(" ", builderMaxBodyBytes)
	res = builderRequest(t, f, http.MethodPost, "/api/prompt-builder/assemble", admin, huge)
	if res.status != http.StatusBadRequest || res.code != "bad_request" {
		t.Fatalf("oversize body = %d %s", res.status, res.body[:min(len(res.body), 200)])
	}
}
