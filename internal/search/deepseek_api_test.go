package search

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	_ Provider = (*DeepSeekAPI)(nil)
	_ Fetcher  = (*DeepSeekAPI)(nil)
)

func TestNewDeepSeekAPIUsesOfficialEndpoints(t *testing.T) {
	t.Parallel()

	provider, err := NewDeepSeekAPI(http.DefaultClient, Config{DeepSeekAPIKey: "test-key"})
	require.NoError(t, err)
	api, ok := provider.(*DeepSeekAPI)
	require.True(t, ok)
	require.Equal(t, deepseekAPISearchEndpoint, api.searchEndpoint)
	require.Equal(t, deepseekAPIFetchEndpoint, api.fetchEndpoint)
}

func TestDeepSeekAPISearch(t *testing.T) {
	t.Parallel()

	var requestBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/v1/tools/search" {
			t.Errorf("path = %s, want /v1/tools/search", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		var err error
		requestBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"results": [
				{
					"title": "First",
					"url": "https://example.com/first",
					"snippet": "Fallback snippet",
					"summary": "Preferred summary",
					"content": "Not requested"
				},
				{
					"title": "Second",
					"url": "https://example.com/second",
					"snippet": "Fallback snippet",
					"summary": ""
				}
			]
		}`))
	}))
	defer srv.Close()

	p := &DeepSeekAPI{
		client:         srv.Client(),
		apiKey:         "test-key",
		searchEndpoint: srv.URL + "/v1/tools/search",
	}
	results, err := p.Search(context.Background(), "golang testing", 2)
	require.NoError(t, err)

	var request deepseekAPISearchRequest
	require.NoError(t, json.Unmarshal(requestBody, &request))
	require.Equal(t, deepseekAPISearchRequest{
		Query:       "golang testing",
		Count:       2,
		NeedContent: false,
	}, request)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(requestBody, &fields))
	require.JSONEq(t, "false", string(fields["need_content"]))

	require.Equal(t, []Result{
		{
			Title:    "First",
			Link:     "https://example.com/first",
			Snippet:  "Preferred summary",
			Position: 1,
		},
		{
			Title:    "Second",
			Link:     "https://example.com/second",
			Snippet:  "Fallback snippet",
			Position: 2,
		},
	}, results)
}

func TestDeepSeekAPISearchCount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		maxResults int
		wantCount  int
	}{
		{name: "zero uses default", maxResults: 0, wantCount: 10},
		{name: "negative uses default", maxResults: -1, wantCount: 10},
		{name: "above maximum is capped", maxResults: 51, wantCount: 50},
		{name: "maximum is preserved", maxResults: 50, wantCount: 50},
		{name: "explicit count is preserved", maxResults: 7, wantCount: 7},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var request deepseekAPISearchRequest
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode request: %v", err)
				}
				_, _ = w.Write([]byte(`{"results":[]}`))
			}))
			defer srv.Close()

			p := &DeepSeekAPI{client: srv.Client(), apiKey: "test-key", searchEndpoint: srv.URL}
			results, err := p.Search(context.Background(), "query", tt.maxResults)
			require.NoError(t, err)
			require.Empty(t, results)
			require.Equal(t, tt.wantCount, request.Count)
			require.False(t, request.NeedContent)
		})
	}
}

func TestDeepSeekAPISearchTruncatesResponse(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[
			{"title":"First","url":"https://example.com/first"},
			{"title":"Second","url":"https://example.com/second"},
			{"title":"Third","url":"https://example.com/third"}
		]}`))
	}))
	defer srv.Close()

	p := &DeepSeekAPI{client: srv.Client(), apiKey: "test-key", searchEndpoint: srv.URL}
	results, err := p.Search(context.Background(), "query", 2)
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.Equal(t, "First", results[0].Title)
	require.Equal(t, "Second", results[1].Title)
	require.Equal(t, 2, results[1].Position)
}

func TestDeepSeekAPIFetch(t *testing.T) {
	t.Parallel()

	var request deepseekAPIFetchRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/v1/tools/fetch" {
			t.Errorf("path = %s, want /v1/tools/fetch", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("Authorization = %q, want Bearer test-key", got)
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"title":"Example","content":"# Example\n\nMarkdown body"}`))
	}))
	defer srv.Close()

	p := &DeepSeekAPI{
		client:        srv.Client(),
		apiKey:        "test-key",
		fetchEndpoint: srv.URL + "/v1/tools/fetch",
	}
	content, err := p.Fetch(context.Background(), "https://example.com/article")
	require.NoError(t, err)
	require.Equal(t, "# Example\n\nMarkdown body", content)
	require.Equal(t, deepseekAPIFetchRequest{URL: "https://example.com/article"}, request)
}

func TestDeepSeekAPIRequiresKey(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	defer srv.Close()
	p := &DeepSeekAPI{client: srv.Client(), searchEndpoint: srv.URL, fetchEndpoint: srv.URL}

	_, err := p.Search(context.Background(), "query", 10)
	require.ErrorContains(t, err, "DEEPSEEK_API_KEY")
	_, err = p.Fetch(context.Background(), "https://example.com")
	require.ErrorContains(t, err, "DEEPSEEK_API_KEY")
	require.Zero(t, calls.Load())
}

func TestDeepSeekAPIFetchValidatesURL(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	defer srv.Close()
	p := &DeepSeekAPI{client: srv.Client(), apiKey: "test-key", fetchEndpoint: srv.URL}

	for _, rawURL := range []string{
		"",
		"example.com",
		"/relative",
		"ftp://example.com/file",
		"https:///missing-host",
		"https://user:password@example.com/private",
		"https://example.com/" + strings.Repeat("a", 8192),
		"://invalid",
	} {
		t.Run(rawURL, func(t *testing.T) {
			_, err := p.Fetch(context.Background(), rawURL)
			require.ErrorContains(t, err, "http/https URL")
		})
	}
	require.Zero(t, calls.Load())
}

func TestDeepSeekAPISearchRejectsBlankQuery(t *testing.T) {
	t.Parallel()
	p := &DeepSeekAPI{client: http.DefaultClient, apiKey: "test-key", searchEndpoint: "https://example.com"}
	_, err := p.Search(context.Background(), " \n\t", 10)
	require.ErrorContains(t, err, "query cannot be empty")
}

func TestDeepSeekAPIFetchRejectsEmptyContent(t *testing.T) {
	t.Parallel()

	for _, content := range []string{"", " \n\t"} {
		t.Run(content, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := json.NewEncoder(w).Encode(deepseekAPIFetchResponse{Title: "Empty", Content: content}); err != nil {
					t.Errorf("encode response: %v", err)
				}
			}))
			defer srv.Close()

			p := &DeepSeekAPI{client: srv.Client(), apiKey: "test-key", fetchEndpoint: srv.URL}
			_, err := p.Fetch(context.Background(), "https://example.com")
			require.ErrorContains(t, err, "empty content")
		})
	}
}

func TestDeepSeekAPIHTTPError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		status       int
		responseBody string
		want         []string
	}{
		{
			name:         "unauthorized explains invalid key and API message",
			status:       http.StatusUnauthorized,
			responseBody: `{"error":{"message":"Authentication failed"}}`,
			want:         []string{"key is invalid", "401", "Authentication failed"},
		},
		{
			name:         "OpenAI compatible error message",
			status:       http.StatusTooManyRequests,
			responseBody: `{"error":{"message":"Rate limit exceeded"}}`,
			want:         []string{"429", "Rate limit exceeded"},
		},
		{
			name:         "non JSON response retains status",
			status:       http.StatusInternalServerError,
			responseBody: `upstream unavailable`,
			want:         []string{"500"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.responseBody))
			}))
			defer srv.Close()
			p := &DeepSeekAPI{
				client:         srv.Client(),
				apiKey:         "test-key",
				searchEndpoint: srv.URL,
				fetchEndpoint:  srv.URL,
			}

			_, searchErr := p.Search(context.Background(), "query", 10)
			require.Error(t, searchErr)
			for _, want := range tt.want {
				require.ErrorContains(t, searchErr, want)
			}
			_, fetchErr := p.Fetch(context.Background(), "https://example.com")
			require.Error(t, fetchErr)
			for _, want := range tt.want {
				require.ErrorContains(t, fetchErr, want)
			}
		})
	}
}

func TestDeepSeekAPIRejectsInvalidSuccessResponse(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`not-json`))
	}))
	defer srv.Close()
	p := &DeepSeekAPI{
		client:         srv.Client(),
		apiKey:         "test-key",
		searchEndpoint: srv.URL,
		fetchEndpoint:  srv.URL,
	}

	_, err := p.Search(context.Background(), "query", 10)
	require.ErrorContains(t, err, "failed to parse DeepSeek API search response")
	_, err = p.Fetch(context.Background(), "https://example.com")
	require.ErrorContains(t, err, "failed to parse DeepSeek API fetch response")
}
