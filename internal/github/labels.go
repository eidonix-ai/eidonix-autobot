package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// RepoLabel is one label defined on a GitHub repository.
type RepoLabel struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Color       string `json:"color"`
}

// RepoLabels returns all labels configured on owner/repo, paginated up to 1,000 labels.
func (c *Client) RepoLabels(ctx context.Context, token, name string) ([]RepoLabel, error) {
	var all []RepoLabel
	for page := 1; page <= 10; page++ {
		var batch []RepoLabel
		path := fmt.Sprintf("/repos/%s/labels?per_page=100&page=%d", name, page)
		if _, err := c.fetch(ctx, token, path, &batch, true); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			break
		}
	}
	return all, nil
}

// AddLabels applies labels to an issue or pull request on owner/repo (no-op when labels is empty).
func (c *Client) AddLabels(ctx context.Context, token, name string, number int, labels []string) error {
	var clean []string
	seen := map[string]bool{}
	for _, l := range labels {
		l = strings.TrimSpace(l)
		if l == "" || seen[l] {
			continue
		}
		seen[l] = true
		clean = append(clean, l)
	}
	if len(clean) == 0 {
		return nil
	}
	return c.send(ctx, http.MethodPost, token, fmt.Sprintf("/repos/%s/issues/%d/labels", name, number), map[string][]string{"labels": clean}, nil)
}

// RemoveLabel removes one label from an issue or pull request on owner/repo.
// A 404 (label was not present on the item) is treated as a no-op.
func (c *Client) RemoveLabel(ctx context.Context, token, name string, number int, label string) error {
	label = strings.TrimSpace(label)
	if label == "" {
		return nil
	}
	path := fmt.Sprintf("/repos/%s/issues/%d/labels/%s", name, number, url.PathEscape(label))
	err := c.send(ctx, http.MethodDelete, token, path, nil, nil)
	if errors.Is(err, ErrNoRepo) {
		return nil
	}
	return err
}
