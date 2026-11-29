package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRepoLabelsAndMutations(t *testing.T) {
	var added []string
	var removed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/labels":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode([]RepoLabel{
				{Name: "bug", Description: "Something isn't working", Color: "d73a4a"},
				{Name: "triage:review", Description: "Needs implementation review", Color: "0075ca"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/42/labels":
			var body struct {
				Labels []string `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode add body: %v", err)
			}
			added = append(added, body.Labels...)
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`[]`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/42/labels/"):
			name := strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/42/labels/")
			if name == "missing" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			removed = append(removed, name)
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	ctx := context.Background()

	labels, err := c.RepoLabels(ctx, "tok", "o/r")
	if err != nil || len(labels) != 2 || labels[1].Name != "triage:review" {
		t.Fatalf("RepoLabels = %+v, %v", labels, err)
	}
	if err := c.AddLabels(ctx, "tok", "o/r", 42, []string{"bug", "bug", " triage:review ", ""}); err != nil {
		t.Fatalf("AddLabels: %v", err)
	}
	if strings.Join(added, ",") != "bug,triage:review" {
		t.Fatalf("added = %v", added)
	}
	if err := c.RemoveLabel(ctx, "tok", "o/r", 42, "triage:investigate"); err != nil {
		t.Fatalf("RemoveLabel: %v", err)
	}
	if err := c.RemoveLabel(ctx, "tok", "o/r", 42, "missing"); err != nil {
		t.Fatalf("RemoveLabel 404 should be no-op, got: %v", err)
	}
	if strings.Join(removed, ",") != "triage:investigate" {
		t.Fatalf("removed = %v", removed)
	}
}
