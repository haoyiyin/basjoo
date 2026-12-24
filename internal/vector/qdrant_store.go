package vector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
)

const (
	defaultQdrantURL     = "http://localhost:6333"
	defaultQdrantTimeout = 30 * time.Second
)

// QdrantStore talks to Qdrant's REST API v1. It is selected when
// VECTOR_BACKEND=qdrant and is otherwise optional.
type QdrantStore struct {
	baseURL string
	apiKey  string
	client  *http.Client
}

// NewQdrantStore builds a Qdrant-backed store from configuration.
func NewQdrantStore(cfg *config.Config) *QdrantStore {
	baseURL := defaultQdrantURL
	apiKey := ""
	timeout := defaultQdrantTimeout
	if cfg != nil {
		if strings.TrimSpace(cfg.QdrantURL) != "" {
			baseURL = strings.TrimRight(strings.TrimSpace(cfg.QdrantURL), "/")
		}
		apiKey = cfg.QdrantAPIKey
		if cfg.QdrantTimeout > 0 {
			timeout = time.Duration(cfg.QdrantTimeout * float64(time.Second))
		}
	}
	return &QdrantStore{
		baseURL: baseURL,
		apiKey:  apiKey,
		client:  &http.Client{Timeout: timeout},
	}
}

// NewQdrantStoreWithClient allows tests/callers to supply an HTTP client.
func NewQdrantStoreWithClient(cfg *config.Config, client *http.Client) *QdrantStore {
	store := NewQdrantStore(cfg)
	if client != nil {
		store.client = client
	}
	return store
}

func (s *QdrantStore) collectionURL(name, suffix string) string {
	return s.baseURL + "/collections/" + url.PathEscape(name) + suffix
}

func (s *QdrantStore) do(ctx context.Context, method, target string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.apiKey != "" {
		req.Header.Set("api-key", s.apiKey)
	}
	client := s.client
	if client == nil {
		client = &http.Client{Timeout: defaultQdrantTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, payload, nil
}

func qdrantHTTPError(status int, body []byte, target string) error {
	message := strings.TrimSpace(string(body))
	if message == "" {
		return fmt.Errorf("qdrant %s returned status %d", target, status)
	}
	return fmt.Errorf("qdrant %s returned status %d: %s", target, status, message)
}

func (s *QdrantStore) ensureCollection(ctx context.Context, name string, dimension int) (string, error) {
	target := s.collectionURL(name, "")
	status, body, err := s.do(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	switch status {
	case http.StatusOK:
		existing, ok := parseCollectionDimension(body)
		if ok && existing != dimension {
			return "", fmt.Errorf(
				"collection %s has dimension %d, expected %d; use reset",
				name, existing, dimension,
			)
		}
		if !ok {
			// Treat an unparseable collection as existing with unknown width;
			// creating it again would hide a real mismatch.
			return name, nil
		}
		return name, nil
	case http.StatusNotFound:
		// Create below.
	default:
		return "", qdrantHTTPError(status, body, target)
	}

	createBody := map[string]any{
		"vectors": map[string]any{
			"size":     dimension,
			"distance": "Cosine",
		},
	}
	status, body, err = s.do(ctx, http.MethodPut, target, createBody)
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", qdrantHTTPError(status, body, target)
	}
	return name, nil
}

func parseCollectionDimension(body []byte) (int, bool) {
	var info struct {
		Result struct {
			Config struct {
				Params struct {
					Vectors json.RawMessage `json:"vectors"`
				} `json:"params"`
			} `json:"config"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return 0, false
	}
	raw := bytes.TrimSpace(info.Result.Config.Params.Vectors)
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var direct struct {
		Size int `json:"size"`
	}
	if err := json.Unmarshal(raw, &direct); err == nil && direct.Size > 0 {
		return direct.Size, true
	}
	var named map[string]struct {
		Size int `json:"size"`
	}
	if err := json.Unmarshal(raw, &named); err == nil && len(named) > 0 {
		for _, value := range named {
			if value.Size > 0 {
				return value.Size, true
			}
		}
	}
	return 0, false
}

func (s *QdrantStore) EnsureCollection(ctx context.Context, kbID string, dimension int) (string, error) {
	return s.ensureCollection(ctx, KBCollectionName(kbID), dimension)
}

func (s *QdrantStore) EnsureQACollection(ctx context.Context, kbID string, dimension int) (string, error) {
	return s.ensureCollection(ctx, QACollectionName(kbID), dimension)
}

func (s *QdrantStore) deleteCollection(ctx context.Context, name string) error {
	target := s.collectionURL(name, "")
	status, body, err := s.do(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status < 200 || status >= 300 {
		return qdrantHTTPError(status, body, target)
	}
	return nil
}

func (s *QdrantStore) DeleteCollection(ctx context.Context, kbID string) error {
	return s.deleteCollection(ctx, KBCollectionName(kbID))
}

func (s *QdrantStore) DeleteQACollection(ctx context.Context, kbID string) error {
	return s.deleteCollection(ctx, QACollectionName(kbID))
}

type qdrantPoint struct {
	ID      string         `json:"id"`
	Vector  []float32      `json:"vector"`
	Payload map[string]any `json:"payload"`
}

func (s *QdrantStore) upsertPoints(ctx context.Context, collection string, points []qdrantPoint, batchSize int) (int, error) {
	if len(points) == 0 {
		return 0, nil
	}
	if batchSize <= 0 {
		batchSize = 100
	}
	target := s.collectionURL(collection, "/points?wait=true")
	total := 0
	for start := 0; start < len(points); start += batchSize {
		end := start + batchSize
		if end > len(points) {
			end = len(points)
		}
		batch := make([]qdrantPoint, 0, end-start)
		for _, point := range points[start:end] {
			if point.ID == "" {
				point.ID = generatePointID()
			}
			if point.Payload == nil {
				point.Payload = map[string]any{}
			}
			batch = append(batch, point)
		}
		status, body, err := s.do(ctx, http.MethodPut, target, map[string]any{"points": batch})
		if err != nil {
			return total, err
		}
		if status < 200 || status >= 300 {
			return total, qdrantHTTPError(status, body, target)
		}
		total += len(batch)
	}
	return total, nil
}

func (s *QdrantStore) BatchUpsertPoints(ctx context.Context, kbID string, points []Point, batchSize int) (int, error) {
	converted := make([]qdrantPoint, 0, len(points))
	for _, point := range points {
		converted = append(converted, qdrantPoint{
			ID:      point.ID,
			Vector:  point.Vector,
			Payload: point.Payload,
		})
	}
	return s.upsertPoints(ctx, KBCollectionName(kbID), converted, batchSize)
}

func (s *QdrantStore) UpsertQAPoint(ctx context.Context, kbID, qaID string, vector []float32, payload map[string]any) error {
	pts := []qdrantPoint{{ID: qaID, Vector: vector, Payload: payload}}
	_, err := s.upsertPoints(ctx, QACollectionName(kbID), pts, 1)
	return err
}

func (s *QdrantStore) SetQAPayload(ctx context.Context, kbID, qaID string, payload map[string]any) (bool, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	target := s.collectionURL(QACollectionName(kbID), "/points/payload?wait=true")
	body := map[string]any{
		"payload": payload,
		"points":  []string{qaID},
	}
	status, responseBody, err := s.do(ctx, http.MethodPost, target, body)
	if err != nil {
		return false, err
	}
	if status == http.StatusNotFound {
		return false, nil
	}
	if status < 200 || status >= 300 {
		return false, qdrantHTTPError(status, responseBody, target)
	}
	return true, nil
}

func (s *QdrantStore) DeletePointsByDocID(ctx context.Context, kbID, docID string) error {
	target := s.collectionURL(KBCollectionName(kbID), "/points/delete?wait=true")
	body := map[string]any{
		"filter": map[string]any{
			"must": []map[string]any{
				{
					"key":   "doc_id",
					"match": map[string]any{"value": docID},
				},
			},
		},
	}
	status, responseBody, err := s.do(ctx, http.MethodPost, target, body)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status < 200 || status >= 300 {
		return qdrantHTTPError(status, responseBody, target)
	}
	return nil
}

func (s *QdrantStore) DeleteQAPoint(ctx context.Context, kbID, qaID string) error {
	target := s.collectionURL(QACollectionName(kbID), "/points/delete?wait=true")
	body := map[string]any{"points": []string{qaID}}
	status, responseBody, err := s.do(ctx, http.MethodPost, target, body)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status < 200 || status >= 300 {
		return qdrantHTTPError(status, responseBody, target)
	}
	return nil
}

type rawQdrantHit struct {
	ID      json.RawMessage `json:"id"`
	Score   float64         `json:"score"`
	Payload map[string]any  `json:"payload"`
}

func decodeRawID(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '"' {
		var id string
		if err := json.Unmarshal(trimmed, &id); err == nil {
			return id
		}
	}
	return string(trimmed)
}

func parseQdrantHits(body []byte) ([]SearchHit, error) {
	var envelope struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	raw := bytes.TrimSpace(envelope.Result)
	if len(raw) == 0 || string(raw) == "null" {
		return []SearchHit{}, nil
	}
	var rawHits []rawQdrantHit
	if raw[0] == '[' {
		if err := json.Unmarshal(raw, &rawHits); err != nil {
			return nil, err
		}
	} else {
		var result struct {
			Points []rawQdrantHit `json:"points"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		rawHits = result.Points
	}
	hits := make([]SearchHit, 0, len(rawHits))
	for _, hit := range rawHits {
		payload := hit.Payload
		if payload == nil {
			payload = map[string]any{}
		}
		hits = append(hits, SearchHit{
			ID:      decodeRawID(hit.ID),
			Score:   hit.Score,
			Payload: payload,
		})
	}
	return hits, nil
}

func (s *QdrantStore) search(ctx context.Context, collection, kbID string, queryVector []float32, topK int) ([]SearchHit, error) {
	if topK <= 0 {
		return []SearchHit{}, nil
	}
	filter := map[string]any{
		"must": []map[string]any{
			{
				"key":   "kb_id",
				"match": map[string]any{"value": kbID},
			},
		},
	}
	target := s.collectionURL(collection, "/points/query")
	body := map[string]any{
		"query":        queryVector,
		"filter":       filter,
		"limit":        topK,
		"with_payload": true,
		"with_vector":  false,
	}
	status, responseBody, err := s.do(ctx, http.MethodPost, target, body)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		// Older Qdrant deployments expose only the /points/search endpoint.
		searchTarget := s.collectionURL(collection, "/points/search")
		searchBody := map[string]any{
			"vector":       queryVector,
			"filter":       filter,
			"limit":        topK,
			"with_payload": true,
			"with_vector":  false,
		}
		searchStatus, searchResponseBody, searchErr := s.do(ctx, http.MethodPost, searchTarget, searchBody)
		if searchErr != nil {
			return nil, searchErr
		}
		if searchStatus == http.StatusNotFound {
			return []SearchHit{}, nil
		}
		if searchStatus < 200 || searchStatus >= 300 {
			return nil, qdrantHTTPError(searchStatus, searchResponseBody, searchTarget)
		}
		responseBody = searchResponseBody
	} else if status < 200 || status >= 300 {
		return nil, qdrantHTTPError(status, responseBody, target)
	}
	hits, err := parseQdrantHits(responseBody)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score == hits[j].Score {
			return hits[i].ID < hits[j].ID
		}
		return hits[i].Score > hits[j].Score
	})
	if len(hits) > topK {
		hits = hits[:topK]
	}
	return hits, nil
}

func (s *QdrantStore) SearchKB(ctx context.Context, kbID string, queryVector []float32, topK int) ([]SearchHit, error) {
	return s.search(ctx, KBCollectionName(kbID), kbID, queryVector, topK)
}

func (s *QdrantStore) SearchQA(ctx context.Context, kbID string, queryVector []float32, topK int) ([]SearchHit, error) {
	return s.search(ctx, QACollectionName(kbID), kbID, queryVector, topK)
}

func (s *QdrantStore) HealthCheck(ctx context.Context) error {
	target := s.baseURL + "/healthz"
	status, body, err := s.do(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return qdrantHTTPError(status, body, target)
	}
	return nil
}
