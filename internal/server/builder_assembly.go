// Ref: .teos/sections/14-prompt-builder.md — deterministic assembly.
package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
)

type builderAssemblyIn struct {
	TemplateID *int64       `json:"template_id"`
	Pack       *string      `json:"pack"`
	Skeleton   *string      `json:"skeleton"`
	Values     optionalJSON `json:"values"`
}

type builderNormalizedValue struct {
	empty     bool
	scalar    string
	toggle    bool
	selectOpt builderOption
	chips     map[string]bool
}

// renderBuilderTokens performs one left-to-right substitution pass. Inserted
// value bytes are never rescanned, so a value containing "{{label}}" remains
// literal output rather than becoming another token expansion.
func renderBuilderTokens(fragment, value, label, items string) string {
	var out strings.Builder
	pos := 0
	for pos < len(fragment) {
		i := strings.Index(fragment[pos:], "{{")
		if i < 0 {
			out.WriteString(fragment[pos:])
			break
		}
		i += pos
		out.WriteString(fragment[pos:i])
		j := strings.Index(fragment[i+2:], "}}")
		if j < 0 {
			out.WriteString(fragment[i:])
			break
		}
		end := i + 2 + j + 2
		switch fragment[i:end] {
		case "{{value}}":
			out.WriteString(value)
		case "{{label}}":
			out.WriteString(label)
		case "{{items}}":
			out.WriteString(items)
		default:
			out.WriteString(fragment[i:end])
		}
		pos = end
	}
	return out.String()
}

func builderCanonicalNumber(v any) (string, bool) {
	var f float64
	switch n := v.(type) {
	case json.Number:
		var err error
		f, err = strconv.ParseFloat(n.String(), 64)
		if err != nil {
			return "", false
		}
	case float64:
		f = n
	case float32:
		f = float64(n)
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case int32:
		f = float64(n)
	default:
		return "", false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", false
	}
	b, err := json.Marshal(f)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func normalizeBuilderValue(f builderFieldData, v any) (builderNormalizedValue, error) {
	fail := func() (builderNormalizedValue, error) {
		return builderNormalizedValue{}, fmt.Errorf("value for %s does not match %s type/options", f.Key, f.Type)
	}
	switch f.Type {
	case builderOptionTypeSelect:
		s, ok := v.(string)
		if !ok {
			return fail()
		}
		if s == "" {
			return builderNormalizedValue{empty: true}, nil
		}
		for _, opt := range f.Options {
			if opt.Value == s {
				return builderNormalizedValue{selectOpt: opt, scalar: s}, nil
			}
		}
		return fail()
	case builderOptionTypeChips:
		arr, ok := v.([]any)
		if !ok {
			return fail()
		}
		declared := optionValues(f.Options)
		seen := map[string]bool{}
		for _, item := range arr {
			s, ok := item.(string)
			if !ok || !declared[s] || seen[s] {
				return fail()
			}
			seen[s] = true
		}
		return builderNormalizedValue{empty: len(seen) == 0, chips: seen}, nil
	case builderFieldTypeText:
		s, ok := v.(string)
		if !ok {
			return fail()
		}
		return builderNormalizedValue{empty: s == "", scalar: s}, nil
	case builderFieldTypeNumber:
		// Empty string is the explicit empty input for number controls. A
		// missing key still falls back to template/default; null remains invalid.
		if s, ok := v.(string); ok && s == "" {
			return builderNormalizedValue{empty: true}, nil
		}
		n, ok := builderCanonicalNumber(v)
		if !ok {
			return fail()
		}
		return builderNormalizedValue{scalar: n}, nil
	case builderFieldTypeToggle:
		b, ok := v.(bool)
		if !ok {
			return fail()
		}
		return builderNormalizedValue{empty: !b, toggle: b, scalar: strconv.FormatBool(b)}, nil
	default:
		return builderNormalizedValue{}, errors.New("unknown field type")
	}
}

func builderValueMap(fields []builderFieldData, pack string) map[string]builderFieldData {
	out := make(map[string]builderFieldData, len(fields))
	for _, f := range fields {
		if f.Pack == pack && f.Enabled {
			out[f.Key] = f
		}
	}
	return out
}

func normalizeBuilderValueSet(values map[string]any, fields map[string]builderFieldData) (map[string]builderNormalizedValue, error) {
	out := make(map[string]builderNormalizedValue, len(values))
	for key, value := range values {
		field, ok := fields[key]
		if !ok {
			return nil, fmt.Errorf("unknown or disabled field value %q", key)
		}
		normalized, err := normalizeBuilderValue(field, value)
		if err != nil {
			return nil, err
		}
		out[key] = normalized
	}
	return out, nil
}

func renderNormalizedBuilderValue(f builderFieldData, value builderNormalizedValue, missing bool) (string, error) {
	if missing {
		switch f.Type {
		case builderOptionTypeSelect, builderOptionTypeChips, builderFieldTypeText, builderFieldTypeNumber:
			return "", nil
		case builderFieldTypeToggle:
			value = builderNormalizedValue{empty: true, toggle: false, scalar: "false"}
		default:
			return "", errors.New("unknown field type")
		}
	}
	if value.empty {
		return "", nil
	}
	switch f.Type {
	case builderOptionTypeSelect:
		fragment := f.Fragment
		if value.selectOpt.Fragment != "" {
			fragment = value.selectOpt.Fragment
		}
		return renderBuilderTokens(fragment, value.selectOpt.Value, value.selectOpt.Label, ""), nil
	case builderOptionTypeChips:
		items := make([]string, 0, len(value.chips))
		raw := make([]string, 0, len(value.chips))
		for _, opt := range f.Options {
			if !value.chips[opt.Value] {
				continue
			}
			raw = append(raw, opt.Value)
			if opt.Fragment != "" {
				items = append(items, renderBuilderTokens(opt.Fragment, opt.Value, opt.Label, ""))
			} else {
				items = append(items, opt.Label)
			}
		}
		joined := strings.Join(items, ", ")
		if f.Fragment == "" {
			return joined, nil
		}
		return renderBuilderTokens(f.Fragment, strings.Join(raw, ", "), f.Label, joined), nil
	case builderFieldTypeText, builderFieldTypeNumber:
		return renderBuilderTokens(f.Fragment, value.scalar, f.Label, ""), nil
	case builderFieldTypeToggle:
		return renderBuilderTokens(f.Fragment, value.scalar, f.Label, ""), nil
	default:
		return "", errors.New("unknown field type")
	}
}

func resolveBuilderValue(f builderFieldData, input, saved map[string]builderNormalizedValue) (builderNormalizedValue, bool, error) {
	if value, ok := input[f.Key]; ok {
		return value, false, nil
	}
	if value, ok := saved[f.Key]; ok {
		return value, false, nil
	}
	if len(f.Default) == 0 {
		return builderNormalizedValue{}, true, nil
	}
	decoded, err := decodeStoredJSON(string(f.Default))
	if err != nil {
		return builderNormalizedValue{}, false, fmt.Errorf("default for %s is invalid", f.Key)
	}
	value, err := normalizeBuilderValue(f, decoded)
	if err != nil {
		return builderNormalizedValue{}, false, err
	}
	return value, false, nil
}

// assembleBuilderData is the pure §14 assembly function. It validates all
// supplied value keys before rendering and returns no partial output.
func assembleBuilderData(pack, skeleton string, savedValues, inputValues map[string]any, fields []builderFieldData) (string, error) {
	pack = strings.TrimSpace(pack)
	if !builderKeyRe.MatchString(pack) {
		return "", errors.New("pack must be a lowercase key string")
	}
	if strings.TrimSpace(skeleton) == "" {
		return "", errors.New("skeleton required")
	}
	if len(skeleton) > builderMaxTemplateBytes {
		return "", errors.New("skeleton too large")
	}
	enabled := builderValueMap(fields, pack)
	saved, err := normalizeBuilderValueSet(savedValues, enabled)
	if err != nil {
		return "", err
	}
	input, err := normalizeBuilderValueSet(inputValues, enabled)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	writeBounded := func(part string) error {
		if out.Len()+len(part) > builderMaxOutputBytes {
			return errors.New("rendered assembly too large")
		}
		out.WriteString(part)
		return nil
	}
	pos := 0
	for pos < len(skeleton) {
		i := strings.Index(skeleton[pos:], "{{")
		if i < 0 {
			if err := writeBounded(skeleton[pos:]); err != nil {
				return "", err
			}
			break
		}
		i += pos
		if err := writeBounded(skeleton[pos:i]); err != nil {
			return "", err
		}
		j := strings.Index(skeleton[i+2:], "}}")
		if j < 0 {
			return "", errors.New("unclosed template placeholder")
		}
		end := i + 2 + j + 2
		token := skeleton[i:end]
		if !builderSkeletonRe.MatchString(token) {
			return "", errors.New("malformed template placeholder " + token)
		}
		key := token[len("{{field:") : len(token)-len("}}")]
		field, ok := enabled[key]
		if !ok {
			return "", fmt.Errorf("unknown or disabled field reference %q", key)
		}
		value, missing, err := resolveBuilderValue(field, input, saved)
		if err != nil {
			return "", err
		}
		rendered, err := renderNormalizedBuilderValue(field, value, missing)
		if err != nil {
			return "", err
		}
		if err := writeBounded(rendered); err != nil {
			return "", err
		}
		pos = end
	}
	return out.String(), nil
}

func assembleBuilderTemplateData(t builderTemplateData, inputValues map[string]any, fields []builderFieldData) (string, error) {
	if !t.Enabled {
		return "", errors.New("template is disabled")
	}
	return assembleBuilderData(t.Pack, t.Skeleton, t.Values, inputValues, fields)
}

func writeBuilderAssemblyInvalid(w http.ResponseWriter, err error) {
	writeErr(w, http.StatusBadRequest, "builder_assembly_invalid", err.Error())
}

func (s *Server) builderFieldsForPack(r *http.Request, pack string) ([]builderFieldData, error) {
	rows, err := s.q.ListBuilderFieldsByPack(r.Context(), pack)
	if err != nil {
		return nil, err
	}
	fields := make([]builderFieldData, 0, len(rows))
	for _, row := range rows {
		field, err := fieldDataFromRow(row)
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
	}
	return fields, nil
}

func (s *Server) assembleBuilder(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	var in builderAssemblyIn
	if err := decodeStrictBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	values := map[string]any{}
	if in.Values.Set {
		if len(in.Values.Raw) > builderMaxJSONBytes {
			writeBuilderAssemblyInvalid(w, errors.New("values JSON too large"))
			return
		}
		parsed, err := parseValuesRaw(in.Values.Raw)
		if err != nil {
			writeBuilderAssemblyInvalid(w, err)
			return
		}
		values = parsed
	}
	templateMode := in.TemplateID != nil
	directMode := in.Pack != nil || in.Skeleton != nil
	if templateMode == directMode {
		writeBuilderAssemblyInvalid(w, errors.New("provide exactly one of template_id or pack+skeleton"))
		return
	}
	if templateMode {
		row, err := s.q.GetBuilderTemplate(r.Context(), *in.TemplateID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeErr(w, http.StatusNotFound, "builder_template_not_found", "no such builder template")
				return
			}
			s.internalErr(w, err)
			return
		}
		tmpl, err := templateDataFromRow(row)
		if err != nil {
			s.internalErr(w, err)
			return
		}
		fields, err := s.builderFieldsForPack(r, tmpl.Pack)
		if err != nil {
			s.internalErr(w, err)
			return
		}
		text, err := assembleBuilderTemplateData(tmpl, values, fields)
		if err != nil {
			writeBuilderAssemblyInvalid(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"text": text})
		return
	}
	if in.Pack == nil || in.Skeleton == nil {
		writeBuilderAssemblyInvalid(w, errors.New("pack and skeleton are required together"))
		return
	}
	fields, err := s.builderFieldsForPack(r, *in.Pack)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	text, err := assembleBuilderData(*in.Pack, *in.Skeleton, map[string]any{}, values, fields)
	if err != nil {
		writeBuilderAssemblyInvalid(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}
