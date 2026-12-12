package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/eidonix-ai/autobot/internal/store"
)

// testingRequiredRecord is stored in case_values['merge_ready:testing_required'] when a
// maintainer sends a PR to testing from /merge-ready, binding the Testing Required status and
// requested testing purpose to the PR's head SHA.
type testingRequiredRecord struct {
	SHA   string `json:"sha"`
	By    string `json:"by"`
	At    int64  `json:"at"`
	RunID int64  `json:"run_id,omitempty"`
	Note  string `json:"note,omitempty"`
}

func parseTestingRequired(raw, headSHA string) (*testingRequiredRecord, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false
	}
	var rec testingRequiredRecord
	if json.Unmarshal([]byte(raw), &rec) != nil {
		return nil, false
	}
	if headSHA != "" && rec.SHA != "" && !shaMatches(headSHA, rec.SHA) {
		return nil, false
	}
	return &rec, true
}

// isTestingRequired reports whether it belongs in the "Testing required" category on /merge-ready:
// active testing runs always qualify, and an explicit maintainer "Send to Test" request keeps the
// PR in "Testing required" until tests explicitly pass, fail, or are cleared by a maintainer.
func isTestingRequired(it store.MergeReadyItem, testOutcome string) (*testingRequiredRecord, bool) {
	rec, hasRec := parseTestingRequired(it.TestingRequiredRaw, it.HeadSHA)
	if testOutcome == "running" {
		return rec, true
	}
	if hasRec && testOutcome != "passed" && testOutcome != "failed" {
		return rec, true
	}
	return nil, false
}

// clearTestingRequired handles POST /w/{owner}/{repo}/merge-ready/{number}/test-clear to waive
// an explicit "Testing Required" hold when no test run is currently active.
func (s *Server) clearTestingRequired(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.openWorkspace(w, r)
	if !ok {
		return
	}
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num <= 0 {
		http.NotFound(w, r)
		return
	}
	back := safeReturnPath(r.PostForm.Get("from"), ws.Path()+"/merge-ready")
	if c, cerr := s.st.CaseByNumber(ws.ID, num); cerr == nil && c != nil {
		_ = s.st.SetCaseValue(c.UUID, "merge_ready:testing_required", "", "testing_required")
	}
	_ = s.st.ClearPRQueueTestQueued(ws.ID, num)
	_ = s.st.AddEvent(ws.ID, me(r), fmt.Sprintf("cleared Testing Required on pull request #%d", num))
	http.Redirect(w, r, appendQueryParam(back, "notice", fmt.Sprintf("Cleared Testing Required on %s #%d.", discordRepoPrefix(ws.Name), num)), http.StatusSeeOther)
}
