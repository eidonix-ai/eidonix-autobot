package web

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

const patchOverviewVersion = 1

// cachedPatchOverview stores a per-commit plain-English executive overview of what a merge-ready
// PR does overall in its final form, cached in case_values['merge_ready:patch_overview'] so the
// /merge-ready dashboard renders instantaneously without re-reading PR review-round history.
type cachedPatchOverview struct {
	Version  int    `json:"v,omitempty"`
	SHA      string `json:"sha"`
	Markdown string `json:"markdown,omitempty"`
}

func parseCachedPatchOverview(raw, headSHA string) (*cachedPatchOverview, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var co cachedPatchOverview
	if json.Unmarshal([]byte(raw), &co) != nil {
		return nil, false
	}
	if co.Version < patchOverviewVersion || strings.TrimSpace(co.Markdown) == "" {
		return nil, false
	}
	if headSHA != "" && co.SHA != "" && !shaMatches(headSHA, co.SHA) {
		return nil, false
	}
	return &co, true
}

// distillPatchOverviewAsync runs a single non-blocking LLM call using the workspace's pooled
// default agent model to produce a plain-English summary of what a Ready-to-Merge PR's latest
// final patch does overall against main (ignoring earlier review-round churn), cached per SHA.
func (s *Server) distillPatchOverviewAsync(ws *store.Workspace, it store.MergeReadyItem) {
	if ws == nil || it.CaseUUID == "" || strings.TrimSpace(it.ReviewReport) == "" {
		return
	}
	key := fmt.Sprintf("v%d:%d:%d:%s", patchOverviewVersion, ws.ID, it.Number, it.HeadSHA)
	if _, loaded := s.patchOverviewRunning.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	go func() {
		defer s.patchOverviewRunning.Delete(key)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		_, g, err := s.loadWorkflow(ws, workflow.PR)
		if err != nil {
			log.Printf("patch overview (%s #%d): loadWorkflow: %v", ws.Name, it.Number, err)
			return
		}
		ref := g.Defaults.Agent
		if !ref.Set() {
			ref = g.Defaults.Decision
		}
		if !ref.Set() {
			return
		}
		report := strings.TrimSpace(it.ReviewReport)
		if len(report) > 14000 {
			report = report[:14000]
		}
		vp := strings.TrimSpace(it.ValueProp)
		if len(vp) > 2500 {
			vp = vp[:2500]
		}

		prBodySection := ""
		if sums, serr := s.st.ItemSummaries(ws.ID, []int{it.Number}); serr == nil {
			if selfIt, ok := sums[it.Number]; ok && strings.TrimSpace(selfIt.Body) != "" {
				prBodySection = "\nPR Description (excerpt):\n" + strings.TrimSpace(selfIt.Body) + "\n"
			}
		}
		filesSection := ""
		if files, ferr := s.st.ItemFilePaths(ws.ID, it.Number, 40); ferr == nil && len(files) > 0 {
			filesSection = "\nChanged Files (final diff):\n- " + strings.Join(files, "\n- ") + "\n"
		}

		prompt := fmt.Sprintf(`Repository: %s
PR #%d: %s
Author: %s
%s%s
Value Proposition:
%s

Final Merge-Ready Review Report:
%s

Task:
Write a clear, plain-English **Overview** of what the **latest, final merge-ready version** of this patch does overall against main, for a busy project owner about to click Merge.

Rules:
1. Describe ONLY what this patch does as it stands right now in its final form. Do NOT recount earlier review rounds, back-and-forth edits, or things that were tried and removed ("Round 2 fixed…", "after review feedback…").
2. Write in plain English — focus on behavior, user/operator impact, and architectural effect rather than internal function names, struct fields, or file:line paths.
3. Structure (no top heading, no preamble):
   - One short plain-English paragraph (2–3 sentences) explaining the overall goal and what changes when merged.
   - Followed by 2–4 concise plain-English bullets highlighting the main behavioral pieces of the final patch.
4. Keep it tight (~80–150 words total).`,
			ws.Name, it.Number, it.Title, it.Author, prBodySection, filesSection, vp, report)

		msgs := []agent.Message{
			{Role: "system", Content: "You write concise, jargon-free plain-English patch overviews for repository maintainers reviewing merge-ready pull requests. Output clean Markdown only (no outer heading, no code fences)."},
			{Role: "user", Content: prompt},
		}
		exclude := map[int64]bool{}
		var msg agent.Message
		var gotReply bool
		for attempt := 0; attempt < 3; attempt++ {
			p, apiKey, release, total, aerr := s.acquireStepModel(ctx, ws, ref, false, exclude, true)
			if aerr != nil {
				log.Printf("patch overview (%s #%d): acquire model %s: %v", ws.Name, it.Number, ref.Model, aerr)
				return
			}
			if p.Kind != store.KindOpenAI {
				release(nil)
				return
			}
			wireModel, recordedModel := s.resolveProviderModel(p.ID, ref.Model)
			m, _, cerr := (&agent.OpenAI{Endpoint: p.Endpoint, Key: apiKey, Model: wireModel}).Complete(ctx, msgs, nil)
			release(cerr)
			if cerr == nil {
				msg = m
				gotReply = true
				break
			}
			log.Printf("patch overview (%s #%d): model.Complete (%s) provider=%d:%s: %v", ws.Name, it.Number, formatModelLog(recordedModel, wireModel), p.ID, p.Name, cerr)
			if !ref.Pooled() || ctx.Err() != nil || !isProviderFailoverError(cerr) || attempt+1 >= total {
				return
			}
			exclude[p.ID] = true
		}
		if !gotReply {
			return
		}
		out := strings.TrimSpace(msg.Content)
		if out == "" {
			return
		}
		// Strip accidental leading "## Overview" heading if the model emitted one.
		for _, pfx := range []string{"## Overview\n", "### Overview\n", "**Overview:** ", "**Overview:**\n"} {
			if strings.HasPrefix(out, pfx) {
				out = strings.TrimSpace(strings.TrimPrefix(out, pfx))
			}
		}
		co := cachedPatchOverview{
			Version:  patchOverviewVersion,
			SHA:      it.HeadSHA,
			Markdown: out,
		}
		if b, merr := json.Marshal(co); merr == nil {
			if serr := s.st.SetCaseValue(it.CaseUUID, "merge_ready:patch_overview", string(b), "patch_overview"); serr != nil {
				log.Printf("patch overview (%s #%d): save cache: %v", ws.Name, it.Number, serr)
			}
		}
	}()
}
