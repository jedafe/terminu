package projectos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/jedafe/terminu/internal/files"
)

var ErrPlanStale = errors.New("project corpus plan stale")

type ApplyResult struct {
	Written []string `json:"written"`
	Bytes   int64    `json:"bytes"`
}

type PartialWriteError struct {
	Written []string
	Err     error
}

func (e *PartialWriteError) Error() string {
	return fmt.Sprintf("corpus write incomplete after %d file(s): %v", len(e.Written), e.Err)
}

func (e *PartialWriteError) Unwrap() error { return e.Err }

// ApplyPlan applies a freshly regenerated exact plan. The plan carries hashes
// rather than trusted content: final bytes are recomputed from stored metadata
// plus the bytes present at execution time, then hash-checked again and
// read back after every write. Any drift is loud stale-plan truth.
func ApplyPlan(ctx context.Context, prov files.StorageProvider, rootPath string, raw Input, plan Plan, corpusMaxBytes int64) (ApplyResult, error) {
	in := raw.normalized()
	if err := ValidateMetadata(in); err != nil {
		return ApplyResult{}, fmt.Errorf("%w: %v", ErrInvalidPlan, err)
	}
	docs, err := Profiles()
	if err != nil {
		return ApplyResult{}, err
	}
	targets, err := renderTargets(in, docs[in.Rigor])
	if err != nil {
		return ApplyResult{}, err
	}
	res := ApplyResult{Written: []string{}}
	actions := WriteActions(plan)
	sort.Slice(actions, func(i, j int) bool { return actions[i].Path < actions[j].Path })
	for _, op := range actions {
		if !WhitelistedWrite(op.Path, in.CorpusDir) {
			return res, fmt.Errorf("%w: %s", ErrWriteForbidden, op.Path)
		}
		target, ok := targets[op.Path]
		if !ok {
			return res, fmt.Errorf("%w: plan path absent from regenerated metadata", ErrPlanStale)
		}
		if err := ensureParents(ctx, prov, rootPath, op.Path); err != nil {
			return res, &PartialWriteError{Written: res.Written, Err: err}
		}
		full := joinInstance(rootPath, op.Path)
		var existing []byte
		exists := false
		meta, statErr := prov.Stat(ctx, full)
		switch {
		case statErr == nil:
			exists = true
			if meta.Kind != files.KindFile || meta.Size > corpusMaxBytes {
				return res, &PartialWriteError{Written: res.Written, Err: fmt.Errorf("%w: existing shape changed at %s", ErrPlanStale, op.Path)}
			}
			var truncated bool
			existing, truncated, statErr = readLimited(ctx, prov, full, corpusMaxBytes)
			if statErr == nil && truncated {
				statErr = fmt.Errorf("existing file exceeds merge cap")
			}
		case errors.Is(statErr, files.ErrNotExist):
			existing = nil
		}
		if statErr != nil && !errors.Is(statErr, files.ErrNotExist) {
			return res, &PartialWriteError{Written: res.Written, Err: statErr}
		}
		baseHash := ""
		if exists {
			baseHash = hashBytes(existing)
		}
		if baseHash != op.BaseSHA256 {
			return res, &PartialWriteError{Written: res.Written, Err: fmt.Errorf("%w: base changed at %s", ErrPlanStale, op.Path)}
		}
		final := target.content
		if op.Action == "merge" {
			var mergeErr error
			final, mergeErr = mergeManagedBlock(existing, op.Path, target.content)
			if mergeErr != nil {
				return res, &PartialWriteError{Written: res.Written, Err: fmt.Errorf("%w: %v", ErrPlanStale, mergeErr)}
			}
		}
		if int64(len(final)) != op.Bytes || hashBytes([]byte(final)) != op.AfterSHA256 {
			return res, &PartialWriteError{Written: res.Written, Err: fmt.Errorf("%w: output changed at %s", ErrPlanStale, op.Path)}
		}
		if err := prov.Write(ctx, full, 0, strings.NewReader(final)); err != nil {
			return res, &PartialWriteError{Written: res.Written, Err: err}
		}
		back, truncated, err := readLimited(ctx, prov, full, int64(len(final)))
		if err != nil {
			return res, &PartialWriteError{Written: res.Written, Err: fmt.Errorf("read-back verify %s: %w", op.Path, err)}
		}
		if truncated || !bytes.Equal(back, []byte(final)) {
			return res, &PartialWriteError{Written: res.Written, Err: fmt.Errorf("read-back verify %s: bytes diverged", op.Path)}
		}
		res.Bytes += int64(len(final))
		res.Written = append(res.Written, op.Path)
	}
	return res, nil
}

func ensureParents(ctx context.Context, prov files.StorageProvider, rootPath, rel string) error {
	dir := path.Dir(rel)
	if dir == "." || dir == "/" || dir == "" {
		return nil
	}
	parts := strings.Split(dir, "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("%w: invalid parent path", ErrWriteForbidden)
		}
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		full := joinInstance(rootPath, cur)
		err := prov.Mkdir(ctx, full)
		if err == nil {
			continue
		}
		if errors.Is(err, files.ErrExist) {
			meta, statErr := prov.Stat(ctx, full)
			if statErr == nil && meta.Kind == files.KindDir {
				continue
			}
			if statErr != nil {
				return statErr
			}
			return fmt.Errorf("parent %s is not a directory", cur)
		}
		return err
	}
	return nil
}
