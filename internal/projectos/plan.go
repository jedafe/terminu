package projectos

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/jedafe/terminu/internal/files"
)

var (
	ErrWriteForbidden = errors.New("project write forbidden")
	ErrInvalidPlan    = errors.New("invalid project plan")
)

type writeTarget struct {
	rel     string
	content string
	merge   string
	bridge  bool
}

// BuildPlan renders the selected embedded profile and compares it with
// current filesystem truth through the confined provider. It performs no
// mutation. Overrides are explicit operator decisions keyed by exact relative
// path and become part of the deterministic plan hash.
func BuildPlan(ctx context.Context, prov files.StorageProvider, rootPath string, raw Input, overrides map[string]string, corpusMaxBytes int64) (Plan, error) {
	in := raw.normalized()
	if err := ValidateMetadata(in); err != nil {
		return Plan{}, fmt.Errorf("%w: %v", ErrInvalidPlan, err)
	}
	if corpusMaxBytes <= 0 {
		return Plan{}, fmt.Errorf("%w: corpus file cap must be positive", ErrInvalidPlan)
	}
	docs, err := Profiles()
	if err != nil {
		return Plan{}, err
	}
	doc, ok := docs[in.Rigor]
	if !ok {
		return Plan{}, fmt.Errorf("%w: unknown rigor profile", ErrInvalidPlan)
	}
	targets, err := renderTargets(in, doc)
	if err != nil {
		return Plan{}, err
	}
	for key, mode := range overrides {
		if !closed["mode"][mode] {
			return Plan{}, fmt.Errorf("%w: invalid write decision for %s", ErrInvalidPlan, key)
		}
		if _, ok := targets[key]; !ok {
			return Plan{}, fmt.Errorf("%w: write decision names unknown plan path %s", ErrInvalidPlan, key)
		}
	}
	rels := make([]string, 0, len(targets))
	for rel := range targets {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	plan := Plan{RootPath: rootPath, Profile: in.Rigor, Operations: []Operation{}, Warnings: []string{}}
	for _, rel := range rels {
		t := targets[rel]
		if !WhitelistedWrite(rel, in.CorpusDir) {
			return Plan{}, fmt.Errorf("%w: %s", ErrWriteForbidden, rel)
		}
		if int64(len(t.content)) > corpusMaxBytes {
			return Plan{}, fmt.Errorf("%w: generated artifact %s exceeds corpus cap", ErrInvalidPlan, rel)
		}
		op, warning, err := planOne(ctx, prov, rootPath, rel, t.content, overrides[rel], corpusMaxBytes)
		if err != nil {
			return Plan{}, err
		}
		if warning != "" {
			plan.Warnings = append(plan.Warnings, warning)
		}
		plan.Operations = append(plan.Operations, op)
	}
	plan.PlanHash = hashPlan(plan)
	return plan, nil
}

func renderTargets(in Input, doc ProfileDoc) (map[string]writeTarget, error) {
	out := map[string]writeTarget{}
	surfaces := map[string]bool{}
	for _, s := range in.Surfaces {
		surfaces[s] = true
	}
	include := func(f TemplateFile) bool {
		for _, need := range f.WhenSurfaces {
			if !surfaces[need] {
				return false
			}
		}
		return true
	}
	put := func(rel string, t writeTarget) error {
		if _, dup := out[rel]; dup {
			return fmt.Errorf("%w: rendered path collision at %s — unique rendered paths are required", ErrInvalidPlan, rel)
		}
		out[rel] = t
		return nil
	}
	for _, f := range doc.Files {
		if !include(f) {
			continue
		}
		rel := renderTemplate(f.Path, in, "")
		if !validRelPath(rel) {
			return nil, fmt.Errorf("%w: rendered invalid path %q", ErrInvalidPlan, rel)
		}
		body := renderTemplate(f.Content, in, "")
		if err := checkReservedMarkers(body); err != nil {
			return nil, fmt.Errorf("%w: %s content: %v", ErrInvalidPlan, rel, err)
		}
		if err := put(rel, writeTarget{rel: rel, content: managedBlock(rel, body), merge: f.Merge}); err != nil {
			return nil, err
		}
	}
	selected := map[string]bool{}
	for _, id := range in.Bridges {
		selected[id] = true
	}
	for _, b := range doc.Bridges {
		if !selected[b.ID] {
			continue
		}
		rel := renderTemplate(b.Path, in, b.Path)
		if !validRelPath(rel) {
			return nil, fmt.Errorf("%w: rendered invalid bridge path %q", ErrInvalidPlan, rel)
		}
		body := renderTemplate(b.Content, in, rel)
		if err := checkReservedMarkers(body); err != nil {
			return nil, fmt.Errorf("%w: %s content: %v", ErrInvalidPlan, rel, err)
		}
		if err := put(rel, writeTarget{rel: rel, content: managedBlock(rel, body), merge: b.Merge, bridge: true}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// checkReservedMarkers enforces the §16 reserved-marker rule: rendered
// content must never embed the managed-block markers — including when they
// arrive through operator metadata — because an embedded end marker freezes
// the managed region across every later merge.
func checkReservedMarkers(body string) error {
	if strings.Contains(body, "<!-- project-os:managed") || strings.Contains(body, managedEnd) {
		return fmt.Errorf("content contains reserved managed-block marker bytes")
	}
	return nil
}

func planOne(ctx context.Context, prov files.StorageProvider, rootPath, rel, desired, mode string, maxBytes int64) (Operation, string, error) {
	p := joinInstance(rootPath, rel)
	op := Operation{Path: rel, Merge: MergeManagedBlock, AfterSHA256: hashBytes([]byte(desired)), Bytes: int64(len(desired))}
	meta, err := prov.Stat(ctx, p)
	if err != nil {
		if errors.Is(err, files.ErrNotExist) {
			op.Action = "create"
			op.Diff = UnifiedDiff(rel, nil, []byte(desired))
			op.Reason = "file absent"
			return op, "", nil
		}
		return op, "", err
	}
	if meta.Kind != files.KindFile {
		op.Action = "conflict"
		op.Reason = "existing path is not a regular file"
		return op, rel + ": existing path is " + meta.Kind + "; no write planned", nil
	}
	if meta.Size > maxBytes {
		op.Action = "conflict"
		op.BaseSHA256 = ""
		op.Reason = "existing file exceeds merge cap"
		return op, rel + ": existing file exceeds corpus merge cap; preserved", nil
	}
	existing, truncated, err := readLimited(ctx, prov, p, maxBytes)
	if err != nil {
		return op, "", err
	}
	if truncated {
		op.Action = "conflict"
		op.Reason = "existing file exceeds merge cap"
		return op, rel + ": existing file exceeds corpus merge cap; preserved", nil
	}
	op.BaseSHA256 = hashBytes(existing)
	if mode == "skip" {
		op.Action = "skip"
		op.AfterSHA256 = op.BaseSHA256
		op.Bytes = int64(len(existing))
		op.Reason = "operator chose skip"
		return op, "", nil
	}
	if mode == "replace" {
		if string(existing) == desired {
			op.Action = "unchanged"
			op.Reason = "content already exact"
			return op, "", nil
		}
		op.Action = "replace"
		op.Diff = UnifiedDiff(rel, existing, []byte(desired))
		op.Reason = "operator chose replace"
		return op, "", nil
	}
	merged, err := mergeManagedBlock(existing, rel, desired)
	if err != nil {
		op.Action = "conflict"
		op.Reason = err.Error()
		return op, rel + ": " + err.Error(), nil
	}
	op.AfterSHA256 = hashBytes([]byte(merged))
	op.Bytes = int64(len(merged))
	if merged == string(existing) {
		op.Action = "unchanged"
		op.Reason = "managed content already present"
		return op, "", nil
	}
	op.Action = "merge"
	op.Diff = UnifiedDiff(rel, existing, []byte(merged))
	op.Reason = "existing file merged through managed block"
	return op, "", nil
}

func readLimited(ctx context.Context, prov files.StorageProvider, p string, maxBytes int64) ([]byte, bool, error) {
	rc, err := prov.Read(ctx, p, 0)
	if err != nil {
		return nil, false, err
	}
	defer rc.Close()
	body, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(body)) > maxBytes {
		return nil, true, nil
	}
	return body, false, nil
}

func hashBytes(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

type planHashShape struct {
	RootPath   string      `json:"root_path"`
	Profile    string      `json:"profile"`
	Operations []Operation `json:"operations"`
}

func hashPlan(plan Plan) string {
	ops := make([]Operation, 0, len(plan.Operations))
	for _, op := range plan.Operations {
		op.Diff = ""
		op.Reason = ""
		ops = append(ops, op)
	}
	body, _ := json.Marshal(planHashShape{RootPath: plan.RootPath, Profile: plan.Profile, Operations: ops})
	return hashBytes(body)
}

// WriteActions returns the operations that mutate bytes. The exact plan hash
// already covers no-op decisions; only these actions consume the write path.
func WriteActions(plan Plan) []Operation {
	out := []Operation{}
	for _, op := range plan.Operations {
		switch op.Action {
		case "create", "merge", "replace":
			out = append(out, op)
		}
	}
	return out
}

func NormalizeOverrides(in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}
