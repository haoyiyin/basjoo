package docparse

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	defaultJinaEmbeddingBaseURL        = "https://api.jina.ai/v1"
	defaultSiliconFlowEmbeddingBaseURL = "https://api.siliconflow.cn/v1"
	defaultLocalEmbeddingBaseURL       = "http://local-embed:80/v1"
	defaultOpenAIEmbeddingBaseURL      = "https://api.openai.com/v1"
)

// DefaultEmbeddingBaseURL maps an embedding provider to its default API base.
// `custom` and unknown providers return "" (the caller supplies the URL).
func DefaultEmbeddingBaseURL(provider, localBaseURL string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "jina":
		return defaultJinaEmbeddingBaseURL
	case "siliconflow":
		return defaultSiliconFlowEmbeddingBaseURL
	case "local":
		if strings.TrimSpace(localBaseURL) != "" {
			return localBaseURL
		}
		return defaultLocalEmbeddingBaseURL
	default:
		return ""
	}
}

type embeddingsRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embeddingsResponse struct {
	Data []struct {
		Index     *int      `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

// EmbedTexts calls an OpenAI-compatible /embeddings endpoint in batches of
// EmbedBatchSize and returns the vectors in input order.
func EmbedTexts(ctx context.Context, texts []string, model, baseURL, apiKey string) ([][]float32, error) {
	result := make([][]float32, 0)
	if len(texts) == 0 {
		return result, nil
	}
	base := strings.TrimSpace(baseURL)
	if base == "" {
		base = defaultOpenAIEmbeddingBaseURL
	}
	endpoint := strings.TrimRight(base, "/") + "/embeddings"

	client := &http.Client{Timeout: 60 * time.Second}
	for start := 0; start < len(texts); start += EmbedBatchSize {
		end := start + EmbedBatchSize
		if end > len(texts) {
			end = len(texts)
		}
		batch := texts[start:end]
		payload, err := json.Marshal(embeddingsRequest{Model: model, Input: batch})
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			detail := strings.TrimSpace(string(body))
			if detail != "" {
				return nil, fmt.Errorf("%s from %s: %s", resp.Status, endpoint, detail)
			}
			return nil, fmt.Errorf("%s from %s", resp.Status, endpoint)
		}
		var decoded embeddingsResponse
		if err := json.Unmarshal(body, &decoded); err != nil {
			return nil, fmt.Errorf("invalid embedding response from %s: %w", endpoint, err)
		}
		items := decoded.Data
		// Preserve input order when the provider supplies explicit indices.
		hasIndex := false
		for _, item := range items {
			if item.Index != nil {
				hasIndex = true
				break
			}
		}
		if hasIndex {
			sort.SliceStable(items, func(i, j int) bool {
				left, right := items[i].Index, items[j].Index
				if left == nil && right == nil {
					return false
				}
				if left == nil {
					return false
				}
				if right == nil {
					return true
				}
				return *left < *right
			})
		}
		for _, item := range items {
			result = append(result, item.Embedding)
		}
	}
	return result, nil
}

// ProbeEmbedding embeds one probe string and returns the measured width.
func ProbeEmbedding(ctx context.Context, provider, model, baseURL, apiKey, localBaseURL string) (int, error) {
	base := strings.TrimSpace(baseURL)
	if base == "" {
		base = DefaultEmbeddingBaseURL(provider, localBaseURL)
	}
	if base == "" {
		return 0, fmt.Errorf("embedding base URL is required for provider %q", provider)
	}
	vectors, err := EmbedTexts(ctx, []string{"Basjoo embedding health check"}, model, base, apiKey)
	if err != nil {
		return 0, err
	}
	if len(vectors) == 0 {
		return 0, fmt.Errorf("Embedding provider returned no vectors")
	}
	if len(vectors[0]) == 0 {
		return 0, fmt.Errorf("Embedding provider returned an empty vector")
	}
	return len(vectors[0]), nil
}
