package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/jedafe/terminu/internal/db/gen"
)

func openBuilderTestDB(t *testing.T) (*sql.DB, *gen.Queries) {
	t.Helper()
	ctx := context.Background()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "terminu.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d, gen.New(d)
}

func seedField(pack, key, label string, enabled, version int64) gen.UpsertSeedBuilderFieldParams {
	return gen.UpsertSeedBuilderFieldParams{
		Pack: pack, Key: key, Label: label, Type: "text", Help: "help",
		OptionsJson: "[]", Fragment: "{{value}}", DefaultJson: sql.NullString{},
		Sort: 1, Enabled: enabled, SeedVersion: version,
	}
}

func TestBuilderFieldMigrationAndSeedSyncSemantics(t *testing.T) {
	ctx := context.Background()
	_, q := openBuilderTestDB(t)

	if err := q.UpsertSeedBuilderField(ctx, seedField("coding", "task", "Task", 1, 1)); err != nil {
		t.Fatalf("insert seed field: %v", err)
	}
	row, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "coding", Key: "task"})
	if err != nil {
		t.Fatalf("get seed field: %v", err)
	}
	if row.Origin != "seed" || row.CustomizedAt.Valid || row.Label != "Task" || row.Version != 1 {
		t.Fatalf("seed row = %+v", row)
	}

	// Admin mutation freezes the seed row: later seed sync must preserve both
	// its content and its disabled state.
	updated, err := q.UpdateBuilderField(ctx, gen.UpdateBuilderFieldParams{
		Label: "Operator task", Type: row.Type, Help: row.Help, OptionsJson: row.OptionsJson,
		Fragment: row.Fragment, DefaultJson: row.DefaultJson, Sort: row.Sort, Enabled: 0, ID: row.ID, Version: row.Version,
	})
	if err != nil {
		t.Fatalf("admin update seed field: %v", err)
	}
	if updated.Version != 2 {
		t.Fatalf("field version after mutation = %d", updated.Version)
	}
	if _, err := q.UpdateBuilderField(ctx, gen.UpdateBuilderFieldParams{
		Label: "Stale task", Type: row.Type, Help: row.Help, OptionsJson: row.OptionsJson,
		Fragment: row.Fragment, DefaultJson: row.DefaultJson, Sort: row.Sort, Enabled: 0, ID: row.ID, Version: row.Version,
	}); err == nil {
		t.Fatal("stale field version update unexpectedly succeeded")
	}
	if err := q.UpsertSeedBuilderField(ctx, seedField("coding", "task", "Upstream task", 1, 2)); err != nil {
		t.Fatalf("upsert frozen seed field: %v", err)
	}
	frozen, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "coding", Key: "task"})
	if err != nil {
		t.Fatalf("get frozen field: %v", err)
	}
	if frozen.Label != "Operator task" || frozen.Enabled != 0 || !frozen.CustomizedAt.Valid || frozen.SeedVersion != 1 {
		t.Fatalf("customized seed overwritten: %+v", frozen)
	}

	// Uncustomized seed rows do refresh to the newer seed document.
	if err := q.UpsertSeedBuilderField(ctx, seedField("coding", "verify", "Verify", 1, 1)); err != nil {
		t.Fatalf("insert uncustomized field: %v", err)
	}
	if err := q.UpsertSeedBuilderField(ctx, seedField("coding", "verify", "Verify v2", 1, 2)); err != nil {
		t.Fatalf("refresh uncustomized field: %v", err)
	}
	refreshed, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "coding", Key: "verify"})
	if err != nil {
		t.Fatalf("get refreshed field: %v", err)
	}
	if refreshed.Label != "Verify v2" || refreshed.SeedVersion != 2 || refreshed.CustomizedAt.Valid {
		t.Fatalf("uncustomized seed not refreshed: %+v", refreshed)
	}

	// A custom row owns its (pack,key); a seed upsert must not convert or
	// overwrite it.
	if _, err := q.CreateBuilderField(ctx, gen.CreateBuilderFieldParams{
		Pack: "coding", Key: "constraints", Label: "Constraints", Type: "chips", Help: "",
		OptionsJson: `[{"value":"tests","label":"Tests"}]`, Fragment: "{{items}}",
		DefaultJson: sql.NullString{}, Sort: 2, Enabled: 1, Origin: "custom", SeedVersion: 0,
	}); err != nil {
		t.Fatalf("create custom field: %v", err)
	}
	if err := q.UpsertSeedBuilderField(ctx, seedField("coding", "constraints", "Seed constraints", 1, 1)); err != nil {
		t.Fatalf("seed upsert conflicting custom field: %v", err)
	}
	custom, err := q.GetBuilderFieldByKey(ctx, gen.GetBuilderFieldByKeyParams{Pack: "coding", Key: "constraints"})
	if err != nil {
		t.Fatalf("get custom field: %v", err)
	}
	if custom.Origin != "custom" || custom.Label != "Constraints" {
		t.Fatalf("custom row overwritten by seed sync: %+v", custom)
	}

	if _, err := q.CreateBuilderField(ctx, gen.CreateBuilderFieldParams{
		Pack: "coding", Key: "bad", Label: "Bad", Type: "markdown", Help: "",
		OptionsJson: "[]", Fragment: "", DefaultJson: sql.NullString{}, Sort: 0,
		Enabled: 1, Origin: "custom", SeedVersion: 0,
	}); err == nil {
		t.Fatal("invalid fixed field type accepted")
	}
}

func TestBuilderTemplateMigrationAndSeedSyncSemantics(t *testing.T) {
	ctx := context.Background()
	_, q := openBuilderTestDB(t)
	seed := func(name string, enabled, version int64) gen.UpsertSeedBuilderTemplateParams {
		return gen.UpsertSeedBuilderTemplateParams{
			Pack: "coding", Key: "implementation", Name: name, Description: "desc",
			Skeleton: "Task: {{field:task}}", ValuesJson: "{}", Sort: 1,
			Enabled: enabled, SeedVersion: version,
		}
	}
	if err := q.UpsertSeedBuilderTemplate(ctx, seed("Implementation", 1, 1)); err != nil {
		t.Fatalf("insert seed template: %v", err)
	}
	row, err := q.GetBuilderTemplateByKey(ctx, gen.GetBuilderTemplateByKeyParams{Pack: "coding", Key: "implementation"})
	if err != nil {
		t.Fatalf("get seed template: %v", err)
	}
	if _, err := q.UpdateBuilderTemplate(ctx, gen.UpdateBuilderTemplateParams{
		Name: "Operator implementation", Description: row.Description, Skeleton: row.Skeleton,
		ValuesJson: row.ValuesJson, Sort: row.Sort, Enabled: 0, ID: row.ID, Version: row.Version,
	}); err != nil {
		t.Fatalf("admin update seed template: %v", err)
	}
	if err := q.UpsertSeedBuilderTemplate(ctx, seed("Implementation v2", 1, 2)); err != nil {
		t.Fatalf("upsert frozen template: %v", err)
	}
	frozen, err := q.GetBuilderTemplateByKey(ctx, gen.GetBuilderTemplateByKeyParams{Pack: "coding", Key: "implementation"})
	if err != nil {
		t.Fatalf("get frozen template: %v", err)
	}
	if frozen.Name != "Operator implementation" || frozen.Enabled != 0 || !frozen.CustomizedAt.Valid || frozen.SeedVersion != 1 {
		t.Fatalf("customized template overwritten: %+v", frozen)
	}
}
