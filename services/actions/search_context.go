package actions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mudler/LocalAGI/core/types"
)

var contextSearchClient = &http.Client{
	Timeout:       60 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
}

func (a *SearchAction) runContext(ctx context.Context, query string) (types.ActionResult, error) {
	key := os.Getenv("CONTEXT_DEV_API_KEY")
	if key == "" {
		return types.ActionResult{}, fmt.Errorf("CONTEXT_DEV_API_KEY is required for Context search")
	}
	if strings.TrimSpace(query) == "" {
		return types.ActionResult{}, fmt.Errorf("search query is required")
	}
	if a.results < 1 || a.results > 100 {
		return types.ActionResult{}, fmt.Errorf("Context search results must be between 1 and 100")
	}
	body, _ := json.Marshal(map[string]any{"query": query, "limit": a.results, "index": map[string]any{"id": "web", "highlights": map[string]any{}}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.context.dev/v1/search", bytes.NewReader(body))
	if err != nil {
		return types.ActionResult{}, fmt.Errorf("could not create Context search request")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := contextSearchClient.Do(req)
	if err != nil {
		return types.ActionResult{}, fmt.Errorf("Context search request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return types.ActionResult{}, fmt.Errorf("Context search returned HTTP %d", resp.StatusCode)
	}
	const maxResponseBytes = 4 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		return types.ActionResult{}, fmt.Errorf("could not read Context search response")
	}
	var result struct {
		Results []struct {
			URL         string   `json:"url"`
			Title       string   `json:"title"`
			Description string   `json:"description"`
			Highlights  []string `json:"highlights"`
		} `json:"results"`
	}
	if json.Unmarshal(data, &result) != nil || result.Results == nil {
		return types.ActionResult{}, fmt.Errorf("invalid Context search response")
	}
	urls := []string{}
	passages := []string{}
	for i, r := range result.Results {
		if i >= a.results {
			break
		}
		u, err := url.Parse(r.URL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return types.ActionResult{}, fmt.Errorf("invalid Context search result URL")
		}
		text := strings.Join(r.Highlights, "\n")
		if strings.TrimSpace(text) == "" {
			text = r.Description
		}
		passages = append(passages, strings.TrimSpace(r.Title+"\n"+r.URL+"\n"+text))
		urls = append(urls, r.URL)
	}
	text := strings.Join(passages, "\n\n")
	if len(passages) == 0 {
		text = "No search results found."
	}
	return types.ActionResult{Result: text, Metadata: map[string]interface{}{MetadataUrls: urls}}, nil
}
