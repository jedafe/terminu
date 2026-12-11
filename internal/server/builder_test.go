package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
)

type builderAPIResponse struct {
	status int
	data   json.RawMessage
	code   string
	body   string
}

type builderAPIFixture struct {
	url   string
	login func(user, pass string) string
	close func()
	db    *sql.DB
	home  string
}

func newBuilderAPIFixture(t *testing.T, enabled bool) builderAPIFixture {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	q := gen.New(d)
	for _, u := range []struct{ name, role, pass string }{
		{"admin", "admin", "admin-pass"},
		{"operator", "operator", "operator-pass"},
	} {
		if _, err := q.CreateUser(ctx, gen.CreateUserParams{
			Username: u.name, PasswordHash: auth.HashPassword(u.pass), Role: u.role,
		}); err != nil {
			t.Fatalf("create %s: %v", u.name, err)
		}
	}
	home := filepath.Join(t.TempDir(), "home")
	s := &Server{
		cfg: &config.Config{
			PromptBuilderEnabled: enabled, LocalTargetMode: "host",
			HostUser: "tester", HostHome: home,
		},
		q:        q,
		auth:     auth.New(q, "test-session-secret"),
		br:       broker.New(q),
		mux:      http.NewServeMux(),
		throttle: loginThrottle{fails: map[string][]time.Time{}},
	}
	s.routes()
	srv := httptest.NewServer(s.Handler())
	login := func(user, pass string) string {
		t.Helper()
		res, err := http.Post(srv.URL+"/api/auth/login", "application/json",
			strings.NewReader(`{"username":"`+user+`","password":"`+pass+`"}`))
		if err != nil {
			t.Fatalf("login %s: %v", user, err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("login %s: status %d", user, res.StatusCode)
		}
		for _, ck := range res.Cookies() {
			if ck.Name == auth.CookieName {
				return ck.Name + "=" + ck.Value
			}
		}
		t.Fatalf("login %s: no session cookie", user)
		return ""
	}
	return builderAPIFixture{
		url: srv.URL, login: login, db: d, home: home,
		close: func() { srv.Close(); _ = d.Close() },
	}
}

func builderRequest(t *testing.T, f builderAPIFixture, method, path, cookie, body string) builderAPIResponse {
	t.Helper()
	req, err := http.NewRequest(method, f.url+path, bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	var env struct {
		Data  json.RawMessage `json:"data"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(res.Body)
	_ = json.Unmarshal(buf.Bytes(), &env)
	return builderAPIResponse{status: res.StatusCode, data: env.Data, code: env.Error.Code, body: buf.String()}
}

func TestPromptBuilderFeatureGateAndAuthMeBit(t *testing.T) {
	f := newBuilderAPIFixture(t, false)
	defer f.close()
	admin := f.login("admin", "admin-pass")
	res := builderRequest(t, f, http.MethodGet, "/api/prompt-builder/fields", admin, "")
	if res.status != http.StatusNotFound || res.code != "not_found" {
		t.Fatalf("disabled fields route = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodGet, "/api/auth/me", admin, "")
	if !strings.Contains(res.body, `"prompt_builder_enabled":false`) {
		t.Fatalf("auth me missing disabled feature bit: %s", res.body)
	}

	f2 := newBuilderAPIFixture(t, true)
	defer f2.close()
	admin2 := f2.login("admin", "admin-pass")
	res = builderRequest(t, f2, http.MethodGet, "/api/auth/me", admin2, "")
	if !strings.Contains(res.body, `"prompt_builder_enabled":true`) {
		t.Fatalf("auth me missing enabled feature bit: %s", res.body)
	}
}

func TestBuilderFieldCRUDAccessValidationAndAudit(t *testing.T) {
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	admin := f.login("admin", "admin-pass")
	operator := f.login("operator", "operator-pass")

	createBody := `{
		"pack":"coding","key":"task","label":"Task","type":"select",
		"help":"Choose the work mode",
		"options":[
			{"value":"implement","label":"Implement","fragment":"Implement the change"},
			{"value":"review","label":"Review"}
		],
		"fragment":"Mode: {{label}}",
		"default":"implement","sort":3
	}`
	res := builderRequest(t, f, http.MethodPost, "/api/prompt-builder/fields", admin, createBody)
	if res.status != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", res.status, res.body)
	}
	var created builderFieldOut
	if err := json.Unmarshal(res.data, &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.ID == 0 || created.Pack != "coding" || created.Key != "task" || created.Type != "select" ||
		len(created.Options) != 2 || created.Default != "implement" || !created.Enabled ||
		created.Origin != "custom" || created.SeedVersion != 0 {
		t.Fatalf("created shape: %#v", created)
	}

	// Administrative CRUD projections expose disabled rows and complete saved
	// schema values, so reads are admin-only even though they are not brokered.
	res = builderRequest(t, f, http.MethodGet, "/api/prompt-builder/fields", operator, "")
	if res.status != http.StatusForbidden || res.code != "action_restricted" {
		t.Fatalf("operator list = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodGet, "/api/prompt-builder/fields", admin, "")
	if res.status != http.StatusOK || !strings.Contains(string(res.data), `"key":"task"`) {
		t.Fatalf("admin list = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodPost, "/api/prompt-builder/fields", operator, createBody)
	if res.status != http.StatusForbidden || res.code != "action_restricted" {
		t.Fatalf("operator create status = %d body=%s", res.status, res.body)
	}

	// Provenance is server-owned and option shape is validated as schema input.
	res = builderRequest(t, f, http.MethodPost, "/api/prompt-builder/fields", admin,
		`{"pack":"coding","key":"forged","label":"Forged","type":"text","origin":"seed"}`)
	if res.status != http.StatusBadRequest || res.code != "bad_request" {
		t.Fatalf("forged origin = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodPost, "/api/prompt-builder/fields", admin,
		`{"pack":"coding","key":"badopts","label":"Bad opts","type":"select","options":null}`)
	if res.status != http.StatusBadRequest || res.code != "invalid_builder_schema" {
		t.Fatalf("null options = %d %s", res.status, res.body)
	}

	// Duplicate pack/key is schema validation, never an internal constraint leak.
	res = builderRequest(t, f, http.MethodPost, "/api/prompt-builder/fields", admin, createBody)
	if res.status != http.StatusBadRequest || res.code != "invalid_builder_schema" {
		t.Fatalf("duplicate create = %d %s", res.status, res.body)
	}

	// Immutable identity is rejected rather than silently ignored.
	res = builderRequest(t, f, http.MethodPatch, "/api/prompt-builder/fields/1", admin, `{"key":"renamed"}`)
	if res.status != http.StatusBadRequest || res.code != "invalid_builder_schema" {
		t.Fatalf("immutable field key patch = %d %s", res.status, res.body)
	}

	// A missing mutation version is a conflict, not a silent lost-update
	// permission slip.
	res = builderRequest(t, f, http.MethodPatch, "/api/prompt-builder/fields/1", admin,
		`{"label":"missing version"}`)
	if res.status != http.StatusConflict || res.code != "builder_schema_conflict" {
		t.Fatalf("missing-version field patch = %d %s", res.status, res.body)
	}

	// Explicit null clears the default; omitted values preserve the rest.
	res = builderRequest(t, f, http.MethodPatch, "/api/prompt-builder/fields/1", admin,
		fmt.Sprintf(`{"label":"Task v2","default":null,"enabled":false,"expected_version":%d}`, created.Version))
	if res.status != http.StatusOK {
		t.Fatalf("patch status = %d body=%s", res.status, res.body)
	}
	var patched builderFieldOut
	if err := json.Unmarshal(res.data, &patched); err != nil {
		t.Fatalf("decode patched: %v", err)
	}
	if patched.Label != "Task v2" || patched.Default != nil || patched.Enabled || len(patched.Options) != 2 {
		t.Fatalf("patched shape: %#v", patched)
	}
	res = builderRequest(t, f, http.MethodPatch, "/api/prompt-builder/fields/1", admin,
		fmt.Sprintf(`{"label":"stale write","expected_version":%d}`, created.Version))
	if res.status != http.StatusConflict || res.code != "builder_schema_conflict" {
		t.Fatalf("stale field patch = %d %s", res.status, res.body)
	}

	res = builderRequest(t, f, http.MethodGet, "/api/prompt-builder/fields/1", operator, "")
	if res.status != http.StatusForbidden || res.code != "action_restricted" {
		t.Fatalf("operator detail = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodGet, "/api/prompt-builder/fields/1", admin, "")
	if res.status != http.StatusOK || !strings.Contains(string(res.data), `"enabled":false`) {
		t.Fatalf("admin detail = %d %s", res.status, res.body)
	}

	res = builderRequest(t, f, http.MethodDelete, "/api/prompt-builder/fields/1", admin, "")
	if res.status != http.StatusConflict || res.code != "builder_schema_conflict" {
		t.Fatalf("missing-version field delete = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodDelete, fmt.Sprintf("/api/prompt-builder/fields/1?expected_version=%d", patched.Version), admin, "")
	if res.status != http.StatusOK {
		t.Fatalf("delete = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodGet, "/api/prompt-builder/fields/1", admin, "")
	if res.status != http.StatusNotFound || res.code != "builder_field_not_found" {
		t.Fatalf("deleted detail = %d %s", res.status, res.body)
	}

	rows, err := f.db.Query(`SELECT action, target, argv, result FROM audit_log WHERE action LIKE 'builder.field.%' ORDER BY id`)
	if err != nil {
		t.Fatalf("audit query: %v", err)
	}
	defer rows.Close()
	type auditRow struct{ action, target, argv, result string }
	var audits []auditRow
	for rows.Next() {
		var a auditRow
		if err := rows.Scan(&a.action, &a.target, &a.argv, &a.result); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		audits = append(audits, a)
	}
	if len(audits) != 6 {
		t.Fatalf("builder field audit rows = %#v", audits)
	}
	for i, a := range audits {
		if a.target != "field:coding/task" || a.argv != "[]" {
			t.Fatalf("audit identity/argv row %d: %#v", i, a)
		}
		wantAction := "builder.field.save"
		if i >= 4 {
			wantAction = "builder.field.delete"
		}
		wantResult := "started"
		if i%2 == 1 {
			wantResult = "ok"
		}
		if a.action != wantAction || a.result != wantResult {
			t.Fatalf("audit row %d = %#v, want %s/%s", i, a, wantAction, wantResult)
		}
		if strings.Contains(a.argv, "Implement the change") || strings.Contains(a.target, "Implement the change") {
			t.Fatalf("audit leaks prompt content: %#v", a)
		}
	}
}

func TestBuilderTemplateCRUDValidationAndAudit(t *testing.T) {
	f := newBuilderAPIFixture(t, true)
	defer f.close()
	admin := f.login("admin", "admin-pass")
	operator := f.login("operator", "operator-pass")

	bad := `{"pack":"ops","key":"bad","name":"Bad","skeleton":"Task {{field:task}"}`
	res := builderRequest(t, f, http.MethodPost, "/api/prompt-builder/templates", admin, bad)
	if res.status != http.StatusBadRequest || res.code != "invalid_builder_schema" {
		t.Fatalf("malformed skeleton = %d %s", res.status, res.body)
	}

	res = builderRequest(t, f, http.MethodPost, "/api/prompt-builder/templates", admin,
		`{"pack":"ops","key":"badvalues","name":"Bad values","skeleton":"x","values":null}`)
	if res.status != http.StatusBadRequest || res.code != "invalid_builder_schema" {
		t.Fatalf("null values = %d %s", res.status, res.body)
	}

	createBody := `{
		"pack":"ops","key":"incident-update","name":"Incident update",
		"description":"Structured incident communication",
		"skeleton":"Incident: {{field:summary}}\nEvidence: {{field:evidence}}",
		"values":{"summary":"Database latency elevated"},"sort":2
	}`
	res = builderRequest(t, f, http.MethodPost, "/api/prompt-builder/templates", admin, createBody)
	if res.status != http.StatusCreated {
		t.Fatalf("create template = %d %s", res.status, res.body)
	}
	var created builderTemplateOut
	if err := json.Unmarshal(res.data, &created); err != nil {
		t.Fatalf("decode template: %v", err)
	}
	if created.Pack != "ops" || created.Key != "incident-update" || created.Values["summary"] != "Database latency elevated" ||
		!created.Enabled || created.Origin != "custom" {
		t.Fatalf("template shape: %#v", created)
	}

	res = builderRequest(t, f, http.MethodGet, "/api/prompt-builder/templates", operator, "")
	if res.status != http.StatusForbidden || res.code != "action_restricted" {
		t.Fatalf("operator template list = %d %s", res.status, res.body)
	}

	res = builderRequest(t, f, http.MethodPatch, "/api/prompt-builder/templates/1", admin, `{"pack":"other"}`)
	if res.status != http.StatusBadRequest || res.code != "invalid_builder_schema" {
		t.Fatalf("immutable template pack patch = %d %s", res.status, res.body)
	}
	res = builderRequest(t, f, http.MethodPatch, "/api/prompt-builder/templates/1", admin,
		fmt.Sprintf(`{"values":{"summary":"Latency resolved"},"enabled":false,"expected_version":%d}`, created.Version))
	if res.status != http.StatusOK || !strings.Contains(string(res.data), `"enabled":false`) {
		t.Fatalf("patch template = %d %s", res.status, res.body)
	}
	var patchedTemplate builderTemplateOut
	if err := json.Unmarshal(res.data, &patchedTemplate); err != nil {
		t.Fatalf("decode patched template: %v", err)
	}
	res = builderRequest(t, f, http.MethodDelete, fmt.Sprintf("/api/prompt-builder/templates/1?expected_version=%d", patchedTemplate.Version), admin, "")
	if res.status != http.StatusOK {
		t.Fatalf("delete template = %d %s", res.status, res.body)
	}

	rows, err := f.db.Query(`SELECT action, target, argv, result FROM audit_log WHERE action LIKE 'builder.template.%' ORDER BY id`)
	if err != nil {
		t.Fatalf("audit query: %v", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var action, target, argv, result string
		if err := rows.Scan(&action, &target, &argv, &result); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		count++
		if target != "template:ops/incident-update" || argv != "[]" {
			t.Fatalf("template audit identity/argv: %q %q %q", action, target, argv)
		}
		if strings.Contains(argv, "Database latency") || strings.Contains(target, "Database latency") {
			t.Fatalf("audit leaks template values")
		}
	}
	if count != 6 {
		t.Fatalf("template audit row count = %d, want save/save/delete pairs", count)
	}
}

func TestBuilderValidationTypeMatrix(t *testing.T) {
	opts := []builderOption{{Value: "a", Label: "A"}, {Value: "b", Label: "B"}}
	valid := func(typ string, def json.RawMessage) error {
		d := builderFieldData{
			Pack: "coding", Key: "field", Label: "Field", Type: typ,
			Options: opts, Default: def, Enabled: true,
		}
		if typ == builderFieldTypeText || typ == builderFieldTypeNumber || typ == builderFieldTypeToggle {
			d.Options = nil
		}
		_, _, err := validateBuilderField(&d)
		return err
	}
	for _, tc := range []struct {
		name    string
		typ     string
		def     json.RawMessage
		wantErr bool
	}{
		{"select declared", "select", json.RawMessage(`"a"`), false},
		{"select undeclared", "select", json.RawMessage(`"c"`), true},
		{"chips declared", "chips", json.RawMessage(`["b","a"]`), false},
		{"chips duplicate", "chips", json.RawMessage(`["a","a"]`), true},
		{"chips wrong type", "chips", json.RawMessage(`"a"`), true},
		{"text string", "text", json.RawMessage(`"hello"`), false},
		{"text number", "text", json.RawMessage(`3`), true},
		{"number integer", "number", json.RawMessage(`3`), false},
		{"number overflow", "number", json.RawMessage(`1e999`), true},
		{"toggle true", "toggle", json.RawMessage(`true`), false},
		{"toggle string", "toggle", json.RawMessage(`"true"`), true},
	} {
		if err := valid(tc.typ, tc.def); (err != nil) != tc.wantErr {
			t.Errorf("%s: err=%v wantErr=%v", tc.name, err, tc.wantErr)
		}
	}

	d := builderFieldData{Pack: "Coding", Key: "task", Label: "Task", Type: "text", Enabled: true}
	if _, _, err := validateBuilderField(&d); err == nil {
		t.Fatal("uppercase pack accepted")
	}
	d = builderFieldData{Pack: "coding", Key: "textopts", Label: "Task", Type: "text", Options: opts, Enabled: true}
	if _, _, err := validateBuilderField(&d); err == nil {
		t.Fatal("options accepted on text field")
	}
}

func TestBuilderSchemaEnabledProjection(t *testing.T) {
	fx := newBuilderAPIFixture(t, true)
	defer fx.close()
	if err := SyncBuilderSeeds(context.Background(), fx.db); err != nil {
		t.Fatalf("seed sync: %v", err)
	}
	rr := builderRequest(t, fx, http.MethodGet, "/api/prompt-builder/schema", fx.login("admin", "admin-pass"), "")
	if rr.status != http.StatusOK {
		t.Fatalf("schema status=%d body=%s", rr.status, rr.body)
	}
	var env struct {
		Enabled bool `json:"enabled"`
		Packs   []struct {
			Pack   string `json:"pack"`
			Fields []struct {
				Key string `json:"key"`
			} `json:"fields"`
			Templates []struct {
				Key string `json:"key"`
			} `json:"templates"`
		} `json:"packs"`
	}
	if err := json.Unmarshal(rr.data, &env); err != nil {
		t.Fatal(err)
	}
	if !env.Enabled || len(env.Packs) == 0 {
		t.Fatalf("schema = %+v", env)
	}
	for _, pack := range env.Packs {
		if len(pack.Fields) == 0 || len(pack.Templates) == 0 {
			t.Fatalf("pack %s missing rows: %+v", pack.Pack, pack)
		}
	}
}

func TestBuilderSchemaDisabledProjection(t *testing.T) {
	fx := newBuilderAPIFixture(t, false)
	defer fx.close()
	rr := builderRequest(t, fx, http.MethodGet, "/api/prompt-builder/schema", fx.login("admin", "admin-pass"), "")
	if rr.status != http.StatusOK || !strings.Contains(rr.body, `"enabled":false`) {
		t.Fatalf("disabled schema status=%d body=%s", rr.status, rr.body)
	}
}

func TestCanonicalDefaultPreservesExactNumberAndBoundsExpansion(t *testing.T) {
	def, err := canonicalDefault(json.RawMessage(`1e3`), "number", nil)
	if err != nil {
		t.Fatalf("canonical exponent default: %v", err)
	}
	if !def.Valid || def.String != "1000" {
		t.Fatalf("canonical exponent default = %+v", def)
	}
	def, err = canonicalDefault(json.RawMessage(`9007199254740993`), "number", nil)
	if err != nil {
		t.Fatalf("high-precision default: %v", err)
	}
	if !def.Valid || def.String != "9007199254740993" {
		t.Fatalf("high-precision default = %+v", def)
	}
	if _, err := canonicalDefault(json.RawMessage(`1e999`), "number", nil); err == nil {
		t.Fatal("oversize expanded number default accepted")
	}
}

func TestValidateBuilderTemplateCanonicalizesExactNumbers(t *testing.T) {
	d := builderTemplateData{
		Pack: "coding", Key: "numbers", Name: "Numbers", Skeleton: "{{field:count}}", Enabled: true,
		Values: map[string]any{"count": json.Number("1e3"), "precise": json.Number("9007199254740993")},
	}
	valuesJSON, err := validateBuilderTemplate(&d)
	if err != nil {
		t.Fatalf("validate numeric template values: %v", err)
	}
	var values map[string]json.Number
	if err := json.Unmarshal([]byte(valuesJSON), &values); err != nil {
		t.Fatalf("decode canonical values: %v", err)
	}
	if values["count"].String() != "1000" || values["precise"].String() != "9007199254740993" {
		t.Fatalf("canonical template values = %s", valuesJSON)
	}
	d.Values = map[string]any{"count": json.Number("1e999")}
	if _, err := validateBuilderTemplate(&d); err == nil {
		t.Fatal("oversize expanded numeric template value accepted")
	}
}
