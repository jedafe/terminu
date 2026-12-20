// Ref: .teos/sections/16-project-os.md — copy-mode prompt assembly.
// Copy-mode is a Project OS baseline path: it renders the canonical embedded
// project-os-bootstrap seed shape through the same deterministic
// field/fragment machinery as the prompt builder, but it neither requires
// nor enables TU_PROMPT_BUILDER_ENABLED. Read-tier, non-executing, and never
// operator-customized rows — the embedded seed is the canon shape here.
package server

import (
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/jedafe/terminu/internal/projectos"
)

var (
	copyPromptSeedOnce sync.Once
	copyPromptSeedDoc  *builderSeedDocument
	copyPromptSeedErr  error
)

func copyPromptSeed() (*builderSeedDocument, error) {
	copyPromptSeedOnce.Do(func() {
		docs, err := loadBuilderSeedDocuments()
		if err != nil {
			copyPromptSeedErr = err
			return
		}
		for i := range docs {
			if docs[i].Pack == "project-os-bootstrap" {
				copyPromptSeedDoc = &docs[i]
				return
			}
		}
		copyPromptSeedErr = fmt.Errorf("project-os-bootstrap seed pack missing")
	})
	return copyPromptSeedDoc, copyPromptSeedErr
}

// copyPromptValues maps validated project metadata onto the seed pack's
// field keys. The operator never supplies raw template values directly —
// metadata normalization is the same shape the corpus writer consumes.
func copyPromptValues(in projectos.Input) map[string]any {
	return map[string]any{
		"project_name":   in.Name,
		"project_goal":   in.Purpose,
		"rigor":          in.Rigor,
		"corpus_dir":     in.CorpusDir,
		"repo_state":     in.RepoState,
		"evidence":       strings.Join(in.Evidence, "\n"),
		"open_questions": strings.Join(in.OpenQuestions, "\n"),
		"handoff_notes":  "Provider root: " + in.RootPath,
	}
}

func copyPromptTemplateKey(in projectos.Input) string {
	if in.RepoState == "damaged" {
		return "repair-project-os"
	}
	return "bootstrap-project-os"
}

// projectCopyPrompt is the copy-mode baseline: deterministic text the
// operator copies into their agent. Nothing is pasted, typed, sent, or
// executed — the response is inert text plus its template provenance.
func (s *Server) projectCopyPrompt(w http.ResponseWriter, r *http.Request) {
	if !s.projectsEnabled() {
		writeErr(w, http.StatusNotFound, "project_not_found", "project OS is not enabled")
		return
	}
	var body projectMetadataIn
	if err := decodeControl(r, &body); err != nil {
		writeDecodeErr(w, err, "invalid JSON")
		return
	}
	meta := metadataDefaults(body)
	input := meta.input()
	if err := projectos.ValidateMetadata(input); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	doc, err := copyPromptSeed()
	if err != nil {
		s.internalErr(w, err)
		return
	}
	key := copyPromptTemplateKey(input)
	fields := make([]builderFieldData, 0, len(doc.Fields))
	for _, f := range doc.Fields {
		fields = append(fields, seedFieldData(*doc, f))
	}
	var tmpl *builderTemplateData
	for _, t := range doc.Templates {
		if t.Key == key {
			data := seedTemplateData(*doc, t)
			tmpl = &data
			break
		}
	}
	if tmpl == nil {
		s.internalErr(w, fmt.Errorf("copy-prompt template %s missing from seed pack", key))
		return
	}
	text, err := assembleBuilderTemplateData(*tmpl, copyPromptValues(input), fields)
	if err != nil {
		s.internalErr(w, fmt.Errorf("copy-prompt assembly: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"text":   text,
		"source": doc.Pack + "/" + key,
	})
}
