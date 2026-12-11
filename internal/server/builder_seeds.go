// Ref: .teos/sections/14-prompt-builder.md — backend-owned workload-pack seeds.
package server

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/jedafe/terminu/internal/db/gen"
)

//go:embed builderseeds/*.json
var builderSeedFS embed.FS

type builderSeedDocument struct {
	Pack        string                `json:"pack"`
	SeedVersion int64                 `json:"seed_version"`
	Fields      []builderSeedField    `json:"fields"`
	Templates   []builderSeedTemplate `json:"templates"`
}

type builderSeedField struct {
	Key      string          `json:"key"`
	Label    string          `json:"label"`
	Type     string          `json:"type"`
	Help     string          `json:"help"`
	Options  []builderOption `json:"options"`
	Fragment string          `json:"fragment"`
	Default  json.RawMessage `json:"default"`
	Sort     int64           `json:"sort"`
	Enabled  *bool           `json:"enabled"`
}

type builderSeedTemplate struct {
	Key         string         `json:"key"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Skeleton    string         `json:"skeleton"`
	Values      map[string]any `json:"values"`
	Sort        int64          `json:"sort"`
	Enabled     *bool          `json:"enabled"`
}

func builderSeedEnabled(v *bool) bool { return v == nil || *v }

func seedFieldData(doc builderSeedDocument, in builderSeedField) builderFieldData {
	return builderFieldData{
		Pack: doc.Pack, Key: in.Key, Label: in.Label, Type: in.Type, Help: in.Help,
		Options: append([]builderOption(nil), in.Options...), Fragment: in.Fragment,
		Default: append(json.RawMessage(nil), in.Default...), Sort: in.Sort,
		Enabled: builderSeedEnabled(in.Enabled),
	}
}

func seedTemplateData(doc builderSeedDocument, in builderSeedTemplate) builderTemplateData {
	values := map[string]any{}
	for k, v := range in.Values {
		values[k] = v
	}
	return builderTemplateData{
		Pack: doc.Pack, Key: in.Key, Name: in.Name, Description: in.Description,
		Skeleton: in.Skeleton, Values: values, Sort: in.Sort,
		Enabled: builderSeedEnabled(in.Enabled),
	}
}

func validateBuilderSeedDocument(doc *builderSeedDocument) error {
	if !builderKeyRe.MatchString(doc.Pack) {
		return fmt.Errorf("invalid pack %q", doc.Pack)
	}
	if doc.SeedVersion < 1 {
		return fmt.Errorf("%s: seed_version must be positive", doc.Pack)
	}
	fieldKeys := map[string]bool{}
	fields := make([]builderFieldData, 0, len(doc.Fields))
	for _, in := range doc.Fields {
		if fieldKeys[in.Key] {
			return fmt.Errorf("%s: duplicate field key %s", doc.Pack, in.Key)
		}
		fieldKeys[in.Key] = true
		field := seedFieldData(*doc, in)
		if _, _, err := validateBuilderField(&field); err != nil {
			return fmt.Errorf("%s field %s: %w", doc.Pack, in.Key, err)
		}
		fields = append(fields, field)
	}
	templateKeys := map[string]bool{}
	for _, in := range doc.Templates {
		if templateKeys[in.Key] {
			return fmt.Errorf("%s: duplicate template key %s", doc.Pack, in.Key)
		}
		templateKeys[in.Key] = true
		tmpl := seedTemplateData(*doc, in)
		if _, err := validateBuilderTemplate(&tmpl); err != nil {
			return fmt.Errorf("%s template %s: %w", doc.Pack, in.Key, err)
		}
		if tmpl.Enabled {
			if _, err := assembleBuilderTemplateData(tmpl, map[string]any{}, fields); err != nil {
				return fmt.Errorf("%s template %s does not assemble against seed fields: %w", doc.Pack, in.Key, err)
			}
		}
	}
	return nil
}

func loadBuilderSeedDocuments() ([]builderSeedDocument, error) {
	entries, err := builderSeedFS.ReadDir("builderseeds")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	docs := make([]builderSeedDocument, 0, len(names))
	seenPacks := map[string]bool{}
	for _, name := range names {
		body, err := builderSeedFS.ReadFile("builderseeds/" + name)
		if err != nil {
			return nil, err
		}
		var doc builderSeedDocument
		if err := decodeOneJSON(json.RawMessage(body), &doc, true); err != nil {
			return nil, fmt.Errorf("builder seed %s: %w", name, err)
		}
		if seenPacks[doc.Pack] {
			return nil, fmt.Errorf("duplicate builder seed pack %s", doc.Pack)
		}
		seenPacks[doc.Pack] = true
		if err := validateBuilderSeedDocument(&doc); err != nil {
			return nil, fmt.Errorf("builder seed %s: %w", name, err)
		}
		docs = append(docs, doc)
	}
	return docs, nil
}

// SyncBuilderSeeds installs the embedded workload packs atomically. The sqlc
// upserts preserve custom rows and admin-frozen seed rows; rows absent from
// the current seed documents are disabled rather than deleted.
func SyncBuilderSeeds(ctx context.Context, d *sql.DB) error {
	docs, err := loadBuilderSeedDocuments()
	if err != nil {
		return err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := gen.New(d).WithTx(tx)
	desiredFields := map[string]bool{}
	desiredTemplates := map[string]bool{}
	key := func(pack, rowKey string) string { return pack + "\x00" + rowKey }
	for _, doc := range docs {
		for _, in := range doc.Fields {
			field := seedFieldData(doc, in)
			optionsJSON, defaultJSON, err := validateBuilderField(&field)
			if err != nil {
				return fmt.Errorf("builder seed %s field %s: %w", doc.Pack, in.Key, err)
			}
			enabled := int64(0)
			if field.Enabled {
				enabled = 1
			}
			desiredFields[key(doc.Pack, in.Key)] = true
			if err := q.UpsertSeedBuilderField(ctx, gen.UpsertSeedBuilderFieldParams{
				Pack: field.Pack, Key: field.Key, Label: field.Label, Type: field.Type,
				Help: field.Help, OptionsJson: optionsJSON, Fragment: field.Fragment,
				DefaultJson: defaultJSON, Sort: field.Sort, Enabled: enabled,
				SeedVersion: doc.SeedVersion,
			}); err != nil {
				return fmt.Errorf("sync builder seed field %s/%s: %w", doc.Pack, in.Key, err)
			}
		}
		for _, in := range doc.Templates {
			tmpl := seedTemplateData(doc, in)
			valuesJSON, err := validateBuilderTemplate(&tmpl)
			if err != nil {
				return fmt.Errorf("builder seed %s template %s: %w", doc.Pack, in.Key, err)
			}
			enabled := int64(0)
			if tmpl.Enabled {
				enabled = 1
			}
			desiredTemplates[key(doc.Pack, in.Key)] = true
			if err := q.UpsertSeedBuilderTemplate(ctx, gen.UpsertSeedBuilderTemplateParams{
				Pack: tmpl.Pack, Key: tmpl.Key, Name: tmpl.Name, Description: tmpl.Description,
				Skeleton: tmpl.Skeleton, ValuesJson: valuesJSON, Sort: tmpl.Sort,
				Enabled: enabled, SeedVersion: doc.SeedVersion,
			}); err != nil {
				return fmt.Errorf("sync builder seed template %s/%s: %w", doc.Pack, in.Key, err)
			}
		}
	}
	fields, err := q.ListBuilderFields(ctx)
	if err != nil {
		return err
	}
	for _, row := range fields {
		if row.Origin != "seed" || row.CustomizedAt.Valid || desiredFields[key(row.Pack, row.Key)] || row.Enabled == 0 {
			continue
		}
		if err := q.DisableRetiredUncustomizedSeedBuilderField(ctx, row.ID); err != nil {
			return fmt.Errorf("retire builder seed field %s/%s: %w", row.Pack, row.Key, err)
		}
	}
	templates, err := q.ListBuilderTemplates(ctx)
	if err != nil {
		return err
	}
	for _, row := range templates {
		if row.Origin != "seed" || row.CustomizedAt.Valid || desiredTemplates[key(row.Pack, row.Key)] || row.Enabled == 0 {
			continue
		}
		if err := q.DisableRetiredUncustomizedSeedBuilderTemplate(ctx, row.ID); err != nil {
			return fmt.Errorf("retire builder seed template %s/%s: %w", row.Pack, row.Key, err)
		}
	}
	return tx.Commit()
}
