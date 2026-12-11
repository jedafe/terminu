// Ref: .teos/sections/14-prompt-builder.md — schema CRUD API.
package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/db/gen"
)

const (
	builderMaxNameChars      = 128
	builderMaxHelpChars      = 1024
	builderMaxTemplateBytes  = 8192
	builderMaxOutputBytes    = 64 * 1024
	builderMaxJSONBytes      = 16384
	builderMaxNumberChars    = 256
	builderMaxOptions        = 64
	builderMaxBodyBytes      = 64 * 1024
	builderOptionTypeSelect  = "select"
	builderOptionTypeChips   = "chips"
	builderFieldTypeText     = "text"
	builderFieldTypeNumber   = "number"
	builderFieldTypeToggle   = "toggle"
	builderMutationSucceeded = "ok"
)

var (
	builderKeyRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	builderSkeletonRe   = regexp.MustCompile(`^\{\{field:[a-z0-9][a-z0-9_-]{0,63}\}\}$`)
	errBuilderDuplicate = errors.New("duplicate builder key")
	errBuilderConflict  = errors.New("builder schema row changed concurrently")
)

type builderOption struct {
	Value    string `json:"value"`
	Label    string `json:"label"`
	Fragment string `json:"fragment,omitempty"`
}

// optionalJSON records presence separately from null. PATCH needs that
// distinction: omitted default preserves the row, explicit null clears it.
type optionalJSON struct {
	Set bool
	Raw json.RawMessage
}

func (o *optionalJSON) UnmarshalJSON(b []byte) error {
	o.Set = true
	o.Raw = append(o.Raw[:0], b...)
	return nil
}

type builderFieldIn struct {
	Pack            *string      `json:"pack"`
	Key             *string      `json:"key"`
	Label           *string      `json:"label"`
	Type            *string      `json:"type"`
	Help            *string      `json:"help"`
	Options         optionalJSON `json:"options"`
	Fragment        *string      `json:"fragment"`
	Default         optionalJSON `json:"default"`
	Sort            *int64       `json:"sort"`
	Enabled         *bool        `json:"enabled"`
	ExpectedVersion *int64       `json:"expected_version"`
}

type builderTemplateIn struct {
	Pack            *string      `json:"pack"`
	Key             *string      `json:"key"`
	Name            *string      `json:"name"`
	Description     *string      `json:"description"`
	Skeleton        *string      `json:"skeleton"`
	Values          optionalJSON `json:"values"`
	Sort            *int64       `json:"sort"`
	Enabled         *bool        `json:"enabled"`
	ExpectedVersion *int64       `json:"expected_version"`
}

type builderFieldData struct {
	Pack     string
	Key      string
	Label    string
	Type     string
	Help     string
	Options  []builderOption
	Fragment string
	Default  json.RawMessage // nil means SQL NULL
	Sort     int64
	Enabled  bool
}

type builderTemplateData struct {
	Pack        string
	Key         string
	Name        string
	Description string
	Skeleton    string
	Values      map[string]any
	Sort        int64
	Enabled     bool
}

type builderFieldOut struct {
	ID           int64           `json:"id"`
	Pack         string          `json:"pack"`
	Key          string          `json:"key"`
	Label        string          `json:"label"`
	Type         string          `json:"type"`
	Help         string          `json:"help"`
	Options      []builderOption `json:"options"`
	Fragment     string          `json:"fragment"`
	Default      any             `json:"default"`
	Sort         int64           `json:"sort"`
	Enabled      bool            `json:"enabled"`
	Origin       string          `json:"origin"`
	SeedVersion  int64           `json:"seed_version"`
	CustomizedAt *string         `json:"customized_at"`
	CreatedAt    string          `json:"created_at"`
	UpdatedAt    string          `json:"updated_at"`
	Version      int64           `json:"version"`
}

type builderTemplateOut struct {
	ID           int64          `json:"id"`
	Pack         string         `json:"pack"`
	Key          string         `json:"key"`
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	Skeleton     string         `json:"skeleton"`
	Values       map[string]any `json:"values"`
	Sort         int64          `json:"sort"`
	Enabled      bool           `json:"enabled"`
	Origin       string         `json:"origin"`
	SeedVersion  int64          `json:"seed_version"`
	CustomizedAt *string        `json:"customized_at"`
	CreatedAt    string         `json:"created_at"`
	UpdatedAt    string         `json:"updated_at"`
	Version      int64          `json:"version"`
}

func (s *Server) promptBuilderEnabled() bool {
	return s.cfg != nil && s.cfg.PromptBuilderEnabled
}

func writeBuilderDisabled(w http.ResponseWriter) {
	writeErr(w, http.StatusNotFound, "not_found", "prompt builder disabled")
}

func decodeStrictBody(r *http.Request, dst any) error {
	if r.ContentLength > builderMaxBodyBytes {
		return errors.New("request body too large")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, builderMaxBodyBytes+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("multiple JSON values")
	}
	return nil
}

func decodeOneJSON(raw json.RawMessage, dst any, disallow bool) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if disallow {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON data")
	}
	return nil
}

func nullStringPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	out := v.String
	return &out
}

func runeLenOK(s string, max int) bool { return utf8.RuneCountInString(s) <= max }

func parseBuilderOptions(raw json.RawMessage) ([]builderOption, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("options must be an array")
	}
	var opts []builderOption
	if err := decodeOneJSON(raw, &opts, true); err != nil {
		return nil, fmt.Errorf("options must be an array of objects: %w", err)
	}
	if opts == nil {
		opts = []builderOption{}
	}
	return opts, nil
}

func optionValues(opts []builderOption) map[string]bool {
	out := make(map[string]bool, len(opts))
	for _, opt := range opts {
		out[opt.Value] = true
	}
	return out
}

func decodeStoredJSON(raw string) (any, error) {
	var v any
	if err := decodeOneJSON(json.RawMessage(raw), &v, false); err != nil {
		return nil, err
	}
	return v, nil
}

func canonicalDefault(raw json.RawMessage, fieldType string, opts []builderOption) (sql.NullString, error) {
	null := sql.NullString{}
	if len(raw) == 0 || string(raw) == "null" {
		return null, nil
	}
	v, err := decodeStoredJSON(string(raw))
	if err != nil {
		return null, errors.New("default must be one JSON value")
	}
	if v == nil {
		return null, nil
	}
	declared := optionValues(opts)
	fail := errors.New("default does not match field type/options")
	switch fieldType {
	case builderOptionTypeSelect:
		s, ok := v.(string)
		if !ok || (s != "" && !declared[s]) {
			return null, fail
		}
	case builderOptionTypeChips:
		arr, ok := v.([]any)
		if !ok {
			return null, fail
		}
		seen := map[string]bool{}
		for _, item := range arr {
			s, ok := item.(string)
			if !ok || !declared[s] || seen[s] {
				return null, fail
			}
			seen[s] = true
		}
	case builderFieldTypeText:
		if _, ok := v.(string); !ok {
			return null, fail
		}
	case builderFieldTypeNumber:
		n, ok := v.(json.Number)
		if !ok {
			return null, fail
		}
		canonical, ok := builderCanonicalNumber(n)
		if !ok {
			return null, fail
		}
		v = json.Number(canonical)
	case builderFieldTypeToggle:
		if _, ok := v.(bool); !ok {
			return null, fail
		}
	default:
		return null, errors.New("unknown field type")
	}
	canon, err := json.Marshal(v)
	if err != nil {
		return null, err
	}
	if len(canon) > builderMaxJSONBytes {
		return null, errors.New("default JSON too large")
	}
	return sql.NullString{String: string(canon), Valid: true}, nil
}

func validateBuilderField(d *builderFieldData) (optionsJSON string, defaultJSON sql.NullString, err error) {
	fail := func(msg string) (string, sql.NullString, error) { return "", sql.NullString{}, errors.New(msg) }
	d.Pack = strings.TrimSpace(d.Pack)
	d.Key = strings.TrimSpace(d.Key)
	d.Label = strings.TrimSpace(d.Label)
	if !builderKeyRe.MatchString(d.Pack) || !builderKeyRe.MatchString(d.Key) {
		return fail("pack/key must be lowercase key strings")
	}
	if d.Label == "" || !runeLenOK(d.Label, builderMaxNameChars) {
		return fail("label required (max 128 chars)")
	}
	switch d.Type {
	case builderOptionTypeSelect, builderOptionTypeChips, builderFieldTypeText, builderFieldTypeNumber, builderFieldTypeToggle:
	default:
		return fail("type must be select, chips, text, number, or toggle")
	}
	if !runeLenOK(d.Help, builderMaxHelpChars) {
		return fail("help too long")
	}
	if len(d.Fragment) > builderMaxTemplateBytes {
		return fail("fragment too large")
	}
	if len(d.Options) > builderMaxOptions {
		return fail("too many options")
	}
	seen := map[string]bool{}
	for i, opt := range d.Options {
		if opt.Value == "" || strings.TrimSpace(opt.Value) != opt.Value {
			return fail("option values must be non-empty without surrounding whitespace")
		}
		if strings.TrimSpace(opt.Label) == "" || !runeLenOK(opt.Label, builderMaxNameChars) {
			return fail("option label required")
		}
		if seen[opt.Value] {
			return fail("duplicate option value " + opt.Value)
		}
		seen[opt.Value] = true
		d.Options[i].Label = strings.TrimSpace(opt.Label)
	}
	if d.Type != builderOptionTypeSelect && d.Type != builderOptionTypeChips && len(d.Options) != 0 {
		return fail("options are only valid for select/chips fields")
	}
	if d.Options == nil {
		d.Options = []builderOption{}
	}
	options, err := json.Marshal(d.Options)
	if err != nil {
		return fail("options invalid")
	}
	if len(options) > builderMaxJSONBytes {
		return fail("options JSON too large")
	}
	defaultJSON, err = canonicalDefault(d.Default, d.Type, d.Options)
	if err != nil {
		return fail(err.Error())
	}
	return string(options), defaultJSON, nil
}

func canonicalizeBuilderJSONNumbers(v any) (any, error) {
	switch x := v.(type) {
	case json.Number:
		canonical, ok := builderCanonicalNumber(x)
		if !ok {
			return nil, errors.New("number is invalid or expands beyond the numeric limit")
		}
		return json.Number(canonical), nil
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			canonical, err := canonicalizeBuilderJSONNumbers(item)
			if err != nil {
				return nil, err
			}
			out[i] = canonical
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for key, item := range x {
			canonical, err := canonicalizeBuilderJSONNumbers(item)
			if err != nil {
				return nil, err
			}
			out[key] = canonical
		}
		return out, nil
	default:
		return v, nil
	}
}

func validateBuilderTemplate(d *builderTemplateData) (valuesJSON string, err error) {
	d.Pack = strings.TrimSpace(d.Pack)
	d.Key = strings.TrimSpace(d.Key)
	d.Name = strings.TrimSpace(d.Name)
	if !builderKeyRe.MatchString(d.Pack) || !builderKeyRe.MatchString(d.Key) {
		return "", errors.New("pack/key must be lowercase key strings")
	}
	if d.Name == "" || !runeLenOK(d.Name, builderMaxNameChars) {
		return "", errors.New("name required (max 128 chars)")
	}
	if !runeLenOK(d.Description, builderMaxHelpChars) {
		return "", errors.New("description too long")
	}
	if strings.TrimSpace(d.Skeleton) == "" {
		return "", errors.New("skeleton required")
	}
	if len(d.Skeleton) > builderMaxTemplateBytes {
		return "", errors.New("skeleton too large")
	}
	rest := d.Skeleton
	for {
		i := strings.Index(rest, "{{")
		if i < 0 {
			break
		}
		j := strings.Index(rest[i:], "}}")
		if j < 0 {
			return "", errors.New("unclosed template placeholder")
		}
		token := rest[i : i+j+2]
		if !builderSkeletonRe.MatchString(token) {
			return "", errors.New("malformed template placeholder " + token)
		}
		rest = rest[i+j+2:]
	}
	if d.Values == nil {
		d.Values = map[string]any{}
	}
	for key := range d.Values {
		if !builderKeyRe.MatchString(key) {
			return "", errors.New("template value key invalid: " + key)
		}
	}
	canonicalValues, err := canonicalizeBuilderJSONNumbers(d.Values)
	if err != nil {
		return "", fmt.Errorf("template values invalid: %w", err)
	}
	values, err := json.Marshal(canonicalValues)
	if err != nil {
		return "", errors.New("values must be a JSON object")
	}
	if len(values) > builderMaxJSONBytes {
		return "", errors.New("values JSON too large")
	}
	return string(values), nil
}

func parseValuesRaw(raw json.RawMessage) (map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("values must be an object")
	}
	var values map[string]any
	if err := decodeOneJSON(raw, &values, false); err != nil {
		return nil, errors.New("values must be an object")
	}
	if values == nil {
		return nil, errors.New("values must be an object")
	}
	return values, nil
}

func fieldDataFromRow(row gen.BuilderField) (builderFieldData, error) {
	opts, err := parseBuilderOptions(json.RawMessage(row.OptionsJson))
	if err != nil {
		return builderFieldData{}, err
	}
	var def json.RawMessage
	if row.DefaultJson.Valid {
		def = json.RawMessage(row.DefaultJson.String)
	}
	return builderFieldData{
		Pack: row.Pack, Key: row.Key, Label: row.Label, Type: row.Type,
		Help: row.Help, Options: opts, Fragment: row.Fragment, Default: def,
		Sort: row.Sort, Enabled: row.Enabled != 0,
	}, nil
}

func templateDataFromRow(row gen.BuilderTemplate) (builderTemplateData, error) {
	values, err := parseValuesRaw(json.RawMessage(row.ValuesJson))
	if err != nil {
		return builderTemplateData{}, err
	}
	return builderTemplateData{
		Pack: row.Pack, Key: row.Key, Name: row.Name, Description: row.Description,
		Skeleton: row.Skeleton, Values: values, Sort: row.Sort, Enabled: row.Enabled != 0,
	}, nil
}

func createFieldData(in builderFieldIn) (builderFieldData, error) {
	d := builderFieldData{Enabled: true, Options: []builderOption{}}
	if in.Pack != nil {
		d.Pack = *in.Pack
	}
	if in.Key != nil {
		d.Key = *in.Key
	}
	if in.Label != nil {
		d.Label = *in.Label
	}
	if in.Type != nil {
		d.Type = *in.Type
	}
	if in.Help != nil {
		d.Help = *in.Help
	}
	if in.Fragment != nil {
		d.Fragment = *in.Fragment
	}
	if in.Options.Set {
		opts, err := parseBuilderOptions(in.Options.Raw)
		if err != nil {
			return d, err
		}
		d.Options = opts
	}
	if in.Default.Set && string(in.Default.Raw) != "null" {
		d.Default = append(json.RawMessage(nil), in.Default.Raw...)
	}
	if in.Sort != nil {
		d.Sort = *in.Sort
	}
	if in.Enabled != nil {
		d.Enabled = *in.Enabled
	}
	return d, nil
}

func mergeFieldData(cur builderFieldData, in builderFieldIn) (builderFieldData, error) {
	d := cur
	if in.Label != nil {
		d.Label = *in.Label
	}
	if in.Type != nil {
		d.Type = *in.Type
	}
	if in.Help != nil {
		d.Help = *in.Help
	}
	if in.Fragment != nil {
		d.Fragment = *in.Fragment
	}
	if in.Options.Set {
		opts, err := parseBuilderOptions(in.Options.Raw)
		if err != nil {
			return d, err
		}
		d.Options = opts
	}
	if in.Default.Set {
		if string(in.Default.Raw) == "null" {
			d.Default = nil
		} else {
			d.Default = append(json.RawMessage(nil), in.Default.Raw...)
		}
	}
	if in.Sort != nil {
		d.Sort = *in.Sort
	}
	if in.Enabled != nil {
		d.Enabled = *in.Enabled
	}
	return d, nil
}

func createTemplateData(in builderTemplateIn) (builderTemplateData, error) {
	d := builderTemplateData{Enabled: true, Values: map[string]any{}}
	if in.Pack != nil {
		d.Pack = *in.Pack
	}
	if in.Key != nil {
		d.Key = *in.Key
	}
	if in.Name != nil {
		d.Name = *in.Name
	}
	if in.Description != nil {
		d.Description = *in.Description
	}
	if in.Skeleton != nil {
		d.Skeleton = *in.Skeleton
	}
	if in.Values.Set {
		values, err := parseValuesRaw(in.Values.Raw)
		if err != nil {
			return d, err
		}
		d.Values = values
	}
	if in.Sort != nil {
		d.Sort = *in.Sort
	}
	if in.Enabled != nil {
		d.Enabled = *in.Enabled
	}
	return d, nil
}

func mergeTemplateData(cur builderTemplateData, in builderTemplateIn) (builderTemplateData, error) {
	d := cur
	if in.Name != nil {
		d.Name = *in.Name
	}
	if in.Description != nil {
		d.Description = *in.Description
	}
	if in.Skeleton != nil {
		d.Skeleton = *in.Skeleton
	}
	if in.Values.Set {
		values, err := parseValuesRaw(in.Values.Raw)
		if err != nil {
			return d, err
		}
		d.Values = values
	}
	if in.Sort != nil {
		d.Sort = *in.Sort
	}
	if in.Enabled != nil {
		d.Enabled = *in.Enabled
	}
	return d, nil
}

func rowToBuilderField(row gen.BuilderField) (builderFieldOut, error) {
	opts, err := parseBuilderOptions(json.RawMessage(row.OptionsJson))
	if err != nil {
		return builderFieldOut{}, err
	}
	var def any
	if row.DefaultJson.Valid {
		def, err = decodeStoredJSON(row.DefaultJson.String)
		if err != nil {
			return builderFieldOut{}, err
		}
	}
	return builderFieldOut{
		ID: row.ID, Pack: row.Pack, Key: row.Key, Label: row.Label, Type: row.Type,
		Help: row.Help, Options: opts, Fragment: row.Fragment, Default: def,
		Sort: row.Sort, Enabled: row.Enabled != 0, Origin: row.Origin,
		SeedVersion: row.SeedVersion, CustomizedAt: nullStringPtr(row.CustomizedAt),
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Version: row.Version,
	}, nil
}

func rowToBuilderTemplate(row gen.BuilderTemplate) (builderTemplateOut, error) {
	values, err := parseValuesRaw(json.RawMessage(row.ValuesJson))
	if err != nil {
		return builderTemplateOut{}, err
	}
	return builderTemplateOut{
		ID: row.ID, Pack: row.Pack, Key: row.Key, Name: row.Name,
		Description: row.Description, Skeleton: row.Skeleton, Values: values,
		Sort: row.Sort, Enabled: row.Enabled != 0, Origin: row.Origin,
		SeedVersion: row.SeedVersion, CustomizedAt: nullStringPtr(row.CustomizedAt),
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Version: row.Version,
	}, nil
}

func writeBuilderSchemaErr(w http.ResponseWriter, err error) {
	writeErr(w, http.StatusBadRequest, "invalid_builder_schema", err.Error())
}

// Administrative CRUD projections include disabled rows and complete saved
// schema values. They are therefore operator-facing data, unlike the enabled
// composition schema used by every authenticated builder user.
func checkBuilderAdminRead(w http.ResponseWriter, r *http.Request) bool {
	if principal(r).Role == "admin" {
		return true
	}
	writeErr(w, http.StatusForbidden, "action_restricted", "role may not read builder schema administration")
	return false
}

// checkBuilderMutation authorizes before body validation or existence
// probing. Execute repeats the same check with the stable audit target once
// pack/key identity is known; this early check carries no audit row because
// no mutation has been authorized, let alone attempted.
func (s *Server) checkBuilderMutation(w http.ResponseWriter, r *http.Request, action string) bool {
	err := s.br.Check(broker.Op{Actor: principal(r), Action: action, Risk: broker.RiskControlled})
	if err == nil {
		return true
	}
	writeErr(w, http.StatusForbidden, "action_restricted", "role may not mutate builder schema")
	return false
}

func writeBuilderConflict(w http.ResponseWriter) {
	writeErr(w, http.StatusConflict, "builder_schema_conflict", "schema row changed concurrently — reload and retry")
}

func deleteExpectedVersion(r *http.Request) (int64, bool) {
	v, err := strconv.ParseInt(r.URL.Query().Get("expected_version"), 10, 64)
	return v, err == nil && v > 0
}

func (s *Server) writeBuilderBrokerErr(w http.ResponseWriter, err error, notFoundCode, notFoundMsg string) {
	if broker.IsAuditError(err) {
		writeAuditErr(w)
		return
	}
	if errors.Is(err, broker.ErrRestricted) {
		writeErr(w, http.StatusForbidden, "action_restricted", "role may not mutate builder schema")
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, http.StatusNotFound, notFoundCode, notFoundMsg)
		return
	}
	if errors.Is(err, errBuilderConflict) {
		writeBuilderConflict(w)
		return
	}
	if errors.Is(err, errBuilderDuplicate) || strings.Contains(err.Error(), "UNIQUE constraint failed") {
		writeErr(w, http.StatusBadRequest, "invalid_builder_schema", "pack/key already exists")
		return
	}
	s.internalErr(w, err)
}

// Composition schema is the enabled-only projection consumed by the builder
// UI. Rows are grouped by pack and keep backend sort order; CRUD stays the
// administrative complete view and includes disabled rows.
type builderSchemaOut struct {
	Enabled bool                   `json:"enabled"`
	Packs   []builderSchemaPackOut `json:"packs"`
}

type builderSchemaPackOut struct {
	Pack      string               `json:"pack"`
	Fields    []builderFieldOut    `json:"fields"`
	Templates []builderTemplateOut `json:"templates"`
}

func (s *Server) builderSchema(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeJSON(w, http.StatusOK, builderSchemaOut{Enabled: false, Packs: []builderSchemaPackOut{}})
		return
	}
	fields, err := s.q.ListEnabledBuilderFields(r.Context())
	if err != nil {
		s.internalErr(w, err)
		return
	}
	templates, err := s.q.ListEnabledBuilderTemplates(r.Context())
	if err != nil {
		s.internalErr(w, err)
		return
	}
	byPack := map[string]*builderSchemaPackOut{}
	order := []string{}
	packOut := func(pack string) *builderSchemaPackOut {
		if p, ok := byPack[pack]; ok {
			return p
		}
		p := &builderSchemaPackOut{Pack: pack, Fields: []builderFieldOut{}, Templates: []builderTemplateOut{}}
		byPack[pack] = p
		order = append(order, pack)
		return p
	}
	for _, row := range fields {
		out, err := rowToBuilderField(row)
		if err != nil {
			s.internalErr(w, err)
			return
		}
		p := packOut(out.Pack)
		p.Fields = append(p.Fields, out)
	}
	for _, row := range templates {
		out, err := rowToBuilderTemplate(row)
		if err != nil {
			s.internalErr(w, err)
			return
		}
		p := packOut(out.Pack)
		p.Templates = append(p.Templates, out)
	}
	packs := make([]builderSchemaPackOut, 0, len(order))
	for _, pack := range order {
		packs = append(packs, *byPack[pack])
	}
	writeJSON(w, http.StatusOK, builderSchemaOut{Enabled: true, Packs: packs})
}

func (s *Server) listBuilderFields(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	if !checkBuilderAdminRead(w, r) {
		return
	}
	rows, err := s.q.ListBuilderFields(r.Context())
	if err != nil {
		s.internalErr(w, err)
		return
	}
	out := make([]builderFieldOut, 0, len(rows))
	for _, row := range rows {
		item, err := rowToBuilderField(row)
		if err != nil {
			s.internalErr(w, err)
			return
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getBuilderField(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	if !checkBuilderAdminRead(w, r) {
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "field id must be numeric")
		return
	}
	row, err := s.q.GetBuilderField(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "builder_field_not_found", "no such builder field")
			return
		}
		s.internalErr(w, err)
		return
	}
	out, err := rowToBuilderField(row)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) createBuilderField(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	if !s.checkBuilderMutation(w, r, "builder.field.save") {
		return
	}
	var in builderFieldIn
	if err := decodeStrictBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	data, err := createFieldData(in)
	if err != nil {
		writeBuilderSchemaErr(w, err)
		return
	}
	optionsJSON, defaultJSON, err := validateBuilderField(&data)
	if err != nil {
		writeBuilderSchemaErr(w, err)
		return
	}
	if _, err := s.q.GetBuilderFieldByKey(r.Context(), gen.GetBuilderFieldByKeyParams{Pack: data.Pack, Key: data.Key}); err == nil {
		writeBuilderSchemaErr(w, errBuilderDuplicate)
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		s.internalErr(w, err)
		return
	}
	target := "field:" + data.Pack + "/" + data.Key
	var row gen.BuilderField
	err = s.br.Execute(r.Context(), broker.Op{
		Actor: principal(r), Action: "builder.field.save", Target: target, Risk: broker.RiskControlled,
	}, func() error {
		var cerr error
		row, cerr = s.q.CreateBuilderField(r.Context(), gen.CreateBuilderFieldParams{
			Pack: data.Pack, Key: data.Key, Label: data.Label, Type: data.Type,
			Help: data.Help, OptionsJson: optionsJSON, Fragment: data.Fragment,
			DefaultJson: defaultJSON, Sort: data.Sort, Enabled: boolInt(data.Enabled),
			Origin: "custom", SeedVersion: 0,
		})
		return cerr
	})
	if err != nil {
		s.writeBuilderBrokerErr(w, err, "builder_field_not_found", "no such builder field")
		return
	}
	out, err := rowToBuilderField(row)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) patchBuilderField(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	if !s.checkBuilderMutation(w, r, "builder.field.save") {
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "field id must be numeric")
		return
	}
	cur, err := s.q.GetBuilderField(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "builder_field_not_found", "no such builder field")
			return
		}
		s.internalErr(w, err)
		return
	}
	var in builderFieldIn
	if err := decodeStrictBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	if in.Pack != nil || in.Key != nil {
		writeBuilderSchemaErr(w, errors.New("pack/key are immutable — delete and recreate to rename"))
		return
	}
	if in.ExpectedVersion == nil || *in.ExpectedVersion != cur.Version {
		writeBuilderConflict(w)
		return
	}
	base, err := fieldDataFromRow(cur)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	data, err := mergeFieldData(base, in)
	if err != nil {
		writeBuilderSchemaErr(w, err)
		return
	}
	optionsJSON, defaultJSON, err := validateBuilderField(&data)
	if err != nil {
		writeBuilderSchemaErr(w, err)
		return
	}
	target := "field:" + cur.Pack + "/" + cur.Key
	var row gen.BuilderField
	err = s.br.Execute(r.Context(), broker.Op{
		Actor: principal(r), Action: "builder.field.save", Target: target, Risk: broker.RiskControlled,
	}, func() error {
		var uerr error
		row, uerr = s.q.UpdateBuilderField(r.Context(), gen.UpdateBuilderFieldParams{
			Label: data.Label, Type: data.Type, Help: data.Help, OptionsJson: optionsJSON,
			Fragment: data.Fragment, DefaultJson: defaultJSON, Sort: data.Sort,
			Enabled: boolInt(data.Enabled), ID: id, Version: cur.Version,
		})
		if errors.Is(uerr, sql.ErrNoRows) {
			return errBuilderConflict
		}
		return uerr
	})
	if err != nil {
		s.writeBuilderBrokerErr(w, err, "builder_field_not_found", "no such builder field")
		return
	}
	out, err := rowToBuilderField(row)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) deleteBuilderField(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	if !s.checkBuilderMutation(w, r, "builder.field.delete") {
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "field id must be numeric")
		return
	}
	cur, err := s.q.GetBuilderField(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "builder_field_not_found", "no such builder field")
			return
		}
		s.internalErr(w, err)
		return
	}
	if expected, ok := deleteExpectedVersion(r); !ok || expected != cur.Version {
		writeBuilderConflict(w)
		return
	}
	if cur.Origin == "seed" {
		writeBuilderSchemaErr(w, errors.New("seed rows are disabled, not physically deleted"))
		return
	}
	target := "field:" + cur.Pack + "/" + cur.Key
	err = s.br.Execute(r.Context(), broker.Op{
		Actor: principal(r), Action: "builder.field.delete", Target: target, Risk: broker.RiskControlled,
	}, func() error {
		_, derr := s.q.DeleteBuilderField(r.Context(), gen.DeleteBuilderFieldParams{ID: id, Version: cur.Version})
		if errors.Is(derr, sql.ErrNoRows) {
			return errBuilderConflict
		}
		return derr
	})
	if err != nil {
		s.writeBuilderBrokerErr(w, err, "builder_field_not_found", "no such builder field")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": builderMutationSucceeded})
}

func (s *Server) listBuilderTemplates(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	if !checkBuilderAdminRead(w, r) {
		return
	}
	rows, err := s.q.ListBuilderTemplates(r.Context())
	if err != nil {
		s.internalErr(w, err)
		return
	}
	out := make([]builderTemplateOut, 0, len(rows))
	for _, row := range rows {
		item, err := rowToBuilderTemplate(row)
		if err != nil {
			s.internalErr(w, err)
			return
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getBuilderTemplate(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	if !checkBuilderAdminRead(w, r) {
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "template id must be numeric")
		return
	}
	row, err := s.q.GetBuilderTemplate(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "builder_template_not_found", "no such builder template")
			return
		}
		s.internalErr(w, err)
		return
	}
	out, err := rowToBuilderTemplate(row)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) createBuilderTemplate(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	if !s.checkBuilderMutation(w, r, "builder.template.save") {
		return
	}
	var in builderTemplateIn
	if err := decodeStrictBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	data, err := createTemplateData(in)
	if err != nil {
		writeBuilderSchemaErr(w, err)
		return
	}
	valuesJSON, err := validateBuilderTemplate(&data)
	if err != nil {
		writeBuilderSchemaErr(w, err)
		return
	}
	if _, err := s.q.GetBuilderTemplateByKey(r.Context(), gen.GetBuilderTemplateByKeyParams{Pack: data.Pack, Key: data.Key}); err == nil {
		writeBuilderSchemaErr(w, errBuilderDuplicate)
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		s.internalErr(w, err)
		return
	}
	target := "template:" + data.Pack + "/" + data.Key
	var row gen.BuilderTemplate
	err = s.br.Execute(r.Context(), broker.Op{
		Actor: principal(r), Action: "builder.template.save", Target: target, Risk: broker.RiskControlled,
	}, func() error {
		var cerr error
		row, cerr = s.q.CreateBuilderTemplate(r.Context(), gen.CreateBuilderTemplateParams{
			Pack: data.Pack, Key: data.Key, Name: data.Name, Description: data.Description,
			Skeleton: data.Skeleton, ValuesJson: valuesJSON, Sort: data.Sort,
			Enabled: boolInt(data.Enabled), Origin: "custom", SeedVersion: 0,
		})
		return cerr
	})
	if err != nil {
		s.writeBuilderBrokerErr(w, err, "builder_template_not_found", "no such builder template")
		return
	}
	out, err := rowToBuilderTemplate(row)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) patchBuilderTemplate(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	if !s.checkBuilderMutation(w, r, "builder.template.save") {
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "template id must be numeric")
		return
	}
	cur, err := s.q.GetBuilderTemplate(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "builder_template_not_found", "no such builder template")
			return
		}
		s.internalErr(w, err)
		return
	}
	var in builderTemplateIn
	if err := decodeStrictBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	if in.Pack != nil || in.Key != nil {
		writeBuilderSchemaErr(w, errors.New("pack/key are immutable — delete and recreate to rename"))
		return
	}
	if in.ExpectedVersion == nil || *in.ExpectedVersion != cur.Version {
		writeBuilderConflict(w)
		return
	}
	base, err := templateDataFromRow(cur)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	data, err := mergeTemplateData(base, in)
	if err != nil {
		writeBuilderSchemaErr(w, err)
		return
	}
	valuesJSON, err := validateBuilderTemplate(&data)
	if err != nil {
		writeBuilderSchemaErr(w, err)
		return
	}
	target := "template:" + cur.Pack + "/" + cur.Key
	var row gen.BuilderTemplate
	err = s.br.Execute(r.Context(), broker.Op{
		Actor: principal(r), Action: "builder.template.save", Target: target, Risk: broker.RiskControlled,
	}, func() error {
		var uerr error
		row, uerr = s.q.UpdateBuilderTemplate(r.Context(), gen.UpdateBuilderTemplateParams{
			Name: data.Name, Description: data.Description, Skeleton: data.Skeleton,
			ValuesJson: valuesJSON, Sort: data.Sort, Enabled: boolInt(data.Enabled), ID: id, Version: cur.Version,
		})
		if errors.Is(uerr, sql.ErrNoRows) {
			return errBuilderConflict
		}
		return uerr
	})
	if err != nil {
		s.writeBuilderBrokerErr(w, err, "builder_template_not_found", "no such builder template")
		return
	}
	out, err := rowToBuilderTemplate(row)
	if err != nil {
		s.internalErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) deleteBuilderTemplate(w http.ResponseWriter, r *http.Request) {
	if !s.promptBuilderEnabled() {
		writeBuilderDisabled(w)
		return
	}
	if !s.checkBuilderMutation(w, r, "builder.template.delete") {
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "template id must be numeric")
		return
	}
	cur, err := s.q.GetBuilderTemplate(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "builder_template_not_found", "no such builder template")
			return
		}
		s.internalErr(w, err)
		return
	}
	if expected, ok := deleteExpectedVersion(r); !ok || expected != cur.Version {
		writeBuilderConflict(w)
		return
	}
	if cur.Origin == "seed" {
		writeBuilderSchemaErr(w, errors.New("seed rows are disabled, not physically deleted"))
		return
	}
	target := "template:" + cur.Pack + "/" + cur.Key
	err = s.br.Execute(r.Context(), broker.Op{
		Actor: principal(r), Action: "builder.template.delete", Target: target, Risk: broker.RiskControlled,
	}, func() error {
		_, derr := s.q.DeleteBuilderTemplate(r.Context(), gen.DeleteBuilderTemplateParams{ID: id, Version: cur.Version})
		if errors.Is(derr, sql.ErrNoRows) {
			return errBuilderConflict
		}
		return derr
	})
	if err != nil {
		s.writeBuilderBrokerErr(w, err, "builder_template_not_found", "no such builder template")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": builderMutationSucceeded})
}

func boolInt(v bool) int64 {
	if v {
		return 1
	}
	return 0
}
