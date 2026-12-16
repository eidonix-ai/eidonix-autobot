package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/eidonix-ai/autobot/internal/agent"
	"github.com/eidonix-ai/autobot/internal/decisions"
	"github.com/eidonix-ai/autobot/internal/github"
	"github.com/eidonix-ai/autobot/internal/store"
	"github.com/eidonix-ai/autobot/internal/workflow"
)

type classifyResult struct {
	Selected []string
	Remove   []string
	Report   string
	Summary  string
}

// classify runs a Classify block's exclusive choice groups and independent yes/no items in batched
// /v1/decisions (or /v1/systemone) calls of up to 32 questions each.
func (s *Server) classify(ctx context.Context, ws *store.Workspace, c workflow.ClassifySettings, values map[string]string) (*classifyResult, error) {
	groups, err := workflow.ParseClassifySpec(c.Questions)
	if err != nil {
		return nil, err
	}
	if err := s.checkModel(ws, c.Model, true); err != nil {
		return nil, err
	}
	type qMeta struct {
		groupIdx int
		itemIdx  int // -1 for an exclusive group's choice question
		hasNone  bool
	}
	var qs []decisions.Question
	var meta []qMeta
	for gi, g := range groups {
		if g.Exclusive {
			q := decisions.Question{
				Name:         fmt.Sprintf("g%d", gi),
				Type:         "choice",
				Instructions: g.Question,
			}
			hasNone := false
			for _, it := range g.Items {
				if strings.EqualFold(it.Name, "none") {
					hasNone = true
				}
				q.Options = append(q.Options, decisions.Option{Name: it.Name, Description: it.Description})
			}
			if !hasNone {
				q.Options = append(q.Options, decisions.Option{Name: "none", Description: "None of the above apply."})
			}
			qs = append(qs, q)
			meta = append(meta, qMeta{groupIdx: gi, itemIdx: -1, hasNone: hasNone})
			continue
		}
		for ii, it := range g.Items {
			inst := fmt.Sprintf("Does %q apply to this item?", it.Name)
			if it.Description != "" {
				inst = fmt.Sprintf("Does %q apply to this item? %s", it.Name, it.Description)
			}
			qs = append(qs, decisions.Question{
				Name:         fmt.Sprintf("q%d", len(qs)),
				Type:         "yesno",
				Instructions: inst,
			})
			meta = append(meta, qMeta{groupIdx: gi, itemIdx: ii})
		}
	}
	if len(qs) == 0 {
		return nil, errors.New("classify has no questions to ask")
	}

	input := workflow.Render(c.Context, values)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	var allAnswers []decisions.Answer
	for start := 0; start < len(qs); start += 32 {
		end := min(start+32, len(qs))
		var ans []decisions.Answer
		_, err := s.runDecisionWithFailover(ctx, ws, c.Model, "classify", func(p *store.Provider, key, wireModel string) error {
			var err error
			ans, err = decisions.Ask(ctx, p.DecisionAPI(), p.Endpoint, key, wireModel, input, qs[start:end])
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("classification failed: %w", err)
		}
		allAnswers = append(allAnswers, ans...)
	}

	var selected []string
	var remove []string
	selSeen := map[string]bool{}
	remSeen := map[string]bool{}
	addSelected := func(name string) {
		k := strings.ToLower(name)
		if !selSeen[k] {
			selSeen[k] = true
			selected = append(selected, name)
		}
	}
	addRemove := func(name string) {
		k := strings.ToLower(name)
		if !remSeen[k] && !selSeen[k] {
			remSeen[k] = true
			remove = append(remove, name)
		}
	}

	// Build a structured probability report grouped by section.
	var report strings.Builder
	fmt.Fprintf(&report, "Threshold: %.0f%%\n", c.Threshold*100)
	// Map answers back to groups.
	groupAnswers := make([][]int, len(groups))
	for i, m := range meta {
		groupAnswers[m.groupIdx] = append(groupAnswers[m.groupIdx], i)
	}
	for gi, g := range groups {
		fmt.Fprintf(&report, "\n### %s\n", g.Name)
		if g.Exclusive {
			a := allAnswers[groupAnswers[gi][0]]
			// Find the best option (prefer a.Choice, else highest probability).
			winner := a.Choice
			winP := a.Probabilities[winner]
			if winner == "" {
				for opt, prob := range a.Probabilities {
					if prob > winP {
						winner, winP = opt, prob
					}
				}
			}
			applied := winner != "" && !strings.EqualFold(winner, "none") && winP >= c.Threshold
			if applied {
				addSelected(winner)
				for _, it := range g.Items {
					if !strings.EqualFold(it.Name, "none") && !strings.EqualFold(it.Name, winner) {
						addRemove(it.Name)
					}
				}
			}
			type scored struct {
				name string
				p    float64
			}
			var opts []scored
			for _, it := range g.Items {
				opts = append(opts, scored{it.Name, a.Probabilities[it.Name]})
			}
			if !meta[groupAnswers[gi][0]].hasNone {
				opts = append(opts, scored{"none", a.Probabilities["none"]})
			}
			slices.SortFunc(opts, func(x, y scored) int {
				if x.p > y.p {
					return -1
				}
				if x.p < y.p {
					return 1
				}
				return strings.Compare(x.name, y.name)
			})
			for _, o := range opts {
				mark := " "
				if applied && strings.EqualFold(o.name, winner) {
					mark = "✓"
				}
				fmt.Fprintf(&report, "- [%s] `%s`: %.1f%%\n", mark, o.name, o.p*100)
			}
			continue
		}

		type scored struct {
			name string
			p    float64
		}
		var rows []scored
		for _, idx := range groupAnswers[gi] {
			it := g.Items[meta[idx].itemIdx]
			pTrue := allAnswers[idx].PTrue
			rows = append(rows, scored{it.Name, pTrue})
			if pTrue >= c.Threshold {
				addSelected(it.Name)
			}
		}
		slices.SortFunc(rows, func(x, y scored) int {
			if x.p > y.p {
				return -1
			}
			if x.p < y.p {
				return 1
			}
			return strings.Compare(x.name, y.name)
		})
		for _, r := range rows {
			mark := " "
			if r.p >= c.Threshold {
				mark = "✓"
			}
			fmt.Fprintf(&report, "- [%s] `%s`: %.1f%%\n", mark, r.name, r.p*100)
		}
	}

	selText := strings.Join(selected, ", ")
	summary := "No items met threshold"
	if selText != "" {
		summary = fmt.Sprintf("Selected: %s", selText)
	}
	return &classifyResult{
		Selected: selected,
		Remove:   remove,
		Report:   strings.TrimSpace(report.String()),
		Summary:  summary,
	}, nil
}

// applyLabelsStep computes the minimal label diff against the item's current GitHub labels and
// applies it (or writes a preview when Trial or DryRun is active).
func (s *Server) applyLabelsStep(ctx context.Context, rs *runState, al workflow.ApplyLabelsSettings, values map[string]string) stepOutcome {
	if rs.it == nil || rs.run.Item == 0 {
		return stepOutcome{err: errors.New("Apply Labels requires a GitHub pull request or issue")}
	}
	if rs.stopped() {
		return stepOutcome{err: rs.errStopped()}
	}
	add := workflow.ParseLabelList(workflow.Render(al.Add, values))
	remove := workflow.ParseLabelList(workflow.Render(al.Remove, values))
	prefixes := workflow.ParseLabelList(al.ReplacePrefixes)

	toAdd, toRemove := workflow.ComputeLabelDiff(rs.it.labels, add, remove, prefixes)
	formatDiff := func(prefix string) string {
		if len(toAdd) == 0 && len(toRemove) == 0 {
			return prefix + "no label changes"
		}
		var parts []string
		for _, l := range toAdd {
			parts = append(parts, "+"+l)
		}
		for _, l := range toRemove {
			parts = append(parts, "-"+l)
		}
		return prefix + strings.Join(parts, ", ")
	}

	if al.Trial || rs.run.DryRun {
		mode := "Trial: "
		if rs.run.DryRun {
			mode = "Dry run: "
		}
		out := formatDiff(mode)
		return stepOutcome{port: "out", output: out, note: out}
	}
	if len(toAdd) == 0 && len(toRemove) == 0 {
		return stepOutcome{port: "out", output: "No label changes"}
	}

	token, err := s.token(rs.ws)
	if err != nil {
		return stepOutcome{err: err}
	}
	if token == "" {
		return stepOutcome{err: errors.New("connect a GitHub account in Settings before applying labels")}
	}

	if len(toAdd) > 0 {
		if err := s.gh.AddLabels(ctx, token, rs.ws.Name, rs.run.Item, toAdd); err != nil {
			return stepOutcome{err: fmt.Errorf("adding labels: %w", err), transient: github.IsTransient(err)}
		}
	}
	for _, l := range toRemove {
		if err := s.gh.RemoveLabel(ctx, token, rs.ws.Name, rs.run.Item, l); err != nil {
			return stepOutcome{err: fmt.Errorf("removing label %q: %w", l, err), transient: github.IsTransient(err)}
		}
	}

	// Keep rs.it.labels in sync for any downstream steps in this run.
	remSet := map[string]bool{}
	for _, r := range toRemove {
		remSet[strings.ToLower(r)] = true
	}
	var updated []string
	for _, cur := range rs.it.labels {
		if !remSet[strings.ToLower(cur)] {
			updated = append(updated, cur)
		}
	}
	updated = append(updated, toAdd...)
	rs.it.labels = updated

	return stepOutcome{port: "out", output: formatDiff("Applied: ")}
}

// repoLabelsText returns the workspace's GitHub labels formatted for the {repo:labels} tag.
func (s *Server) repoLabelsText(ctx context.Context, ws *store.Workspace) string {
	token, _ := s.token(ws)
	labels, err := s.gh.RepoLabels(ctx, token, ws.Name)
	if err != nil || len(labels) == 0 {
		return ""
	}
	var b strings.Builder
	for _, l := range labels {
		if d := strings.TrimSpace(l.Description); d != "" {
			fmt.Fprintf(&b, "%s: %s\n", l.Name, d)
		} else {
			fmt.Fprintf(&b, "%s\n", l.Name)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// repoLabelsJSON fetches the workspace's GitHub labels and returns them formatted as a Classify
// specification for the "Populate from repo labels" button in the Classify block modal.
func (s *Server) repoLabelsJSON(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	token, err := s.token(ws)
	if err != nil {
		s.fail(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	labels, err := s.gh.RepoLabels(ctx, token, ws.Name)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
		return
	}
	specs := make([]workflow.RepoLabelSpec, 0, len(labels))
	for _, l := range labels {
		specs = append(specs, workflow.RepoLabelSpec{Name: l.Name, Description: l.Description})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"count": len(specs),
		"spec":  workflow.FormatRepoLabelsSpec(specs),
	})
}

func classifyOutcome(res *classifyResult) stepOutcome {
	sel := strings.Join(res.Selected, ", ")
	rem := strings.Join(res.Remove, ", ")
	parts := map[string]string{
		"":          sel,
		".selected": sel,
		".remove":   rem,
		".report":   res.Report,
	}
	return stepOutcome{port: "out", output: res.Summary + "\n\n" + res.Report, tags: parts}
}

func isTransientClassifyErr(err error) bool {
	return agent.IsTransientError(err)
}
