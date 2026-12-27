package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// DeepSeekAPIProvider identifies DeepSeek's standalone Search/Fetch API.
const DeepSeekAPIProvider = "deepseek_api"

const (
	deepseekAPISearchEndpoint = "https://api.deepseek.com/v1/tools/search"
	deepseekAPIFetchEndpoint  = "https://api.deepseek.com/v1/tools/fetch"
)

func init() {
	Register(DeepSeekAPIProvider, NewDeepSeekAPI)
}

// DeepSeekAPI uses DeepSeek's standalone Search and Fetch APIs.
type DeepSeekAPI struct {
	client         *http.Client
	apiKey         string
	searchEndpoint string
	fetchEndpoint  string
}

// NewDeepSeekAPI builds a DeepSeek standalone Search/Fetch API provider.
func NewDeepSeekAPI(client *http.Client, cfg Config) (Provider, error) {
	return &DeepSeekAPI{
		client:         client,
		apiKey:         cfg.DeepSeekAPIKey,
		searchEndpoint: deepseekAPISearchEndpoint,
		fetchEndpoint:  deepseekAPIFetchEndpoint,
	}, nil
}

// Name returns the provider identifier.
func (p *DeepSeekAPI) Name() string { return DeepSeekAPIProvider }

// Search executes a query through DeepSeek's standalone Search API.
func (p *DeepSeekAPI) Search(ctx context.Context, query string, maxResults int) ([]Result, error) {
	if strings.TrimSpace(query) == "" {
		return nil, errors.New("DeepSeek API search query cannot be empty")
	}
	if maxResults <= 0 {
		maxResults = 10
	} else if maxResults > 50 {
		maxResults = 50
	}

	var response deepseekAPISearchResponse
	if err := p.post(ctx, p.searchEndpoint, "search", deepseekAPISearchRequest{
		Query:       query,
		Count:       maxResults,
		NeedContent: false,
	}, &response); err != nil {
		return nil, err
	}

	results := make([]Result, 0, len(response.Results))
	for _, item := range response.Results {
		snippet := item.Summary
		if snippet == "" {
			snippet = item.Snippet
		}
		results = append(results, Result{
			Title:    item.Title,
			Link:     item.URL,
			Snippet:  snippet,
			Position: len(results) + 1,
		})
		if len(results) >= maxResults {
			break
		}
	}
	return results, nil
}

// Fetch retrieves a web page as Markdown through DeepSeek's Fetch API.
func (p *DeepSeekAPI) Fetch(ctx context.Context, rawURL string) (string, error) {
	parsedURL, err := url.Parse(rawURL)
	if len(rawURL) > 8192 || err != nil || parsedURL.Host == "" || parsedURL.User != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return "", fmt.Errorf("DeepSeek API fetch requires a valid http/https URL: %q", rawURL)
	}

	var response deepseekAPIFetchResponse
	if err := p.post(ctx, p.fetchEndpoint, "fetch", deepseekAPIFetchRequest{URL: rawURL}, &response); err != nil {
		return "", err
	}
	if strings.TrimSpace(response.Content) == "" {
		return "", errors.New("DeepSeek API fetch returned empty content")
	}
	return response.Content, nil
}

func (p *DeepSeekAPI) post(ctx context.Context, endpoint, operation string, payload, target any) error {
	if strings.TrimSpace(p.apiKey) == "" {
		return errors.New("DeepSeek API requires DEEPSEEK_API_KEY")
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to encode DeepSeek API %s request: %w", operation, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create DeepSeek API %s request: %w", operation, err)
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to execute DeepSeek API %s: %w", operation, err)
	}
	defer resp.Body.Close()

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read DeepSeek API %s response: %w", operation, err)
	}
	if resp.StatusCode != http.StatusOK {
		return deepseekAPIError(operation, resp.StatusCode, responseBody)
	}
	if err := json.Unmarshal(responseBody, target); err != nil {
		return fmt.Errorf("failed to parse DeepSeek API %s response: %w", operation, err)
	}
	return nil
}

func deepseekAPIError(operation string, statusCode int, body []byte) error {
	var response struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &response)
	message := strings.TrimSpace(response.Error.Message)
	if statusCode == http.StatusUnauthorized {
		if message != "" {
			return fmt.Errorf("DeepSeek API key is invalid (HTTP 401): %s", message)
		}
		return errors.New("DeepSeek API key is invalid (HTTP 401)")
	}
	if message != "" {
		return fmt.Errorf("DeepSeek API %s failed with status code %d: %s", operation, statusCode, message)
	}
	return fmt.Errorf("DeepSeek API %s failed with status code %d", operation, statusCode)
}

type deepseekAPISearchRequest struct {
	Query       string `json:"query"`
	Count       int    `json:"count"`
	NeedContent bool   `json:"need_content"`
}

type deepseekAPISearchResponse struct {
	Results []deepseekAPISearchResult `json:"results"`
}

type deepseekAPISearchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
	Summary string `json:"summary"`
	Content string `json:"content"`
}

type deepseekAPIFetchRequest struct {
	URL string `json:"url"`
}

type deepseekAPIFetchResponse struct {
	Title   string `json:"title"`
	Content string `json:"content"`
}
