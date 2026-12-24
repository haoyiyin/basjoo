package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Message is one chat message in an OpenAI-compatible request.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatOptions describes one completion request.
type ChatOptions struct {
	Messages     []Message
	SystemPrompt string
	Temperature  *float64
	MaxTokens    *int
	Stream       bool
}

// Usage is the token accounting returned by providers.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// StreamEvent is one event emitted by StreamChatCompletion.
type StreamEvent struct {
	Type    string
	Content string
	Elapsed float64
	Usage   *Usage
	Err     error
}

// Service is the LLM provider abstraction.
type Service interface {
	ChatCompletion(ctx context.Context, opts ChatOptions) (reply string, usage *Usage, err error)
	StreamChatCompletion(ctx context.Context, opts ChatOptions) (<-chan StreamEvent, error)
	TestConnection(ctx context.Context) error
	Model() string
}

// FactoryParams carries the resolved agent/provider configuration.
type FactoryParams struct {
	ProviderType   string
	APIKey         string
	APIBase        string
	Model          string
	UseMock        bool
	RetryAttempts  int
	RetryBaseDelay time.Duration
	RetryMaxDelay  time.Duration
	TestTimeout    time.Duration
}

const (
	GoogleOpenAIBaseURL    = "https://generativelanguage.googleapis.com/v1beta/openai"
	GOOGLE_OPENAI_BASE_URL = GoogleOpenAIBaseURL

	openAIBaseURL = "https://api.openai.com/v1"
)

// GoogleOpenAIBase normalises a Google API base to the OpenAI-compatible surface.
func GoogleOpenAIBase(apiBase string) string {
	if apiBase == "" {
		return GoogleOpenAIBaseURL
	}
	normalised := strings.TrimRight(apiBase, "/")
	if strings.HasSuffix(normalised, "/openai") {
		return normalised
	}
	if strings.HasSuffix(normalised, "/v1beta") {
		return normalised + "/openai"
	}
	return normalised
}

// SkipsOpenAITemperature reports whether an OpenAI native model rejects
// temperature overrides (o1/o3/o4 family).
func SkipsOpenAITemperature(model string) bool {
	lowered := strings.ToLower(model)
	return strings.HasPrefix(lowered, "o1") ||
		strings.HasPrefix(lowered, "o3") ||
		strings.HasPrefix(lowered, "o4")
}

// DefaultBaseURL returns the provider's default OpenAI-compatible base URL.
func DefaultBaseURL(providerType string) string {
	switch strings.ToLower(strings.TrimSpace(providerType)) {
	case "openai_native":
		return openAIBaseURL
	case "google":
		return GoogleOpenAIBaseURL
	case "anthropic":
		return "https://api.anthropic.com/v1"
	case "xai":
		return "https://api.x.ai/v1"
	case "openrouter":
		return "https://openrouter.ai/api/v1"
	case "zai":
		return "https://api.z.ai/v1"
	case "deepseek":
		return "https://api.deepseek.com/v1"
	case "volcengine":
		return "https://ark.cn-beijing.volces.com/api/v3"
	case "moonshot":
		return "https://api.moonshot.cn/v1"
	case "aliyun", "aliyun_bailian":
		return "https://dashscope.aliyuncs.com/compatible-mode/v1"
	case "tencentcloud":
		return "https://api.hunyuan.cloud.tencent.com/v1"
	case "siliconflow":
		return "https://api.siliconflow.cn/v1"
	default:
		return openAIBaseURL
	}
}

// DefaultModel returns the provider's default chat model.
func DefaultModel(providerType string) string {
	switch strings.ToLower(strings.TrimSpace(providerType)) {
	case "openai_native":
		return "gpt-6.1-sol"
	case "google":
		return "gemini-3.8-flash"
	case "anthropic":
		return "claude-sonnet-5-5"
	case "xai":
		return "grok-4.7"
	case "openrouter":
		return "openai/gpt-6.1-sol"
	case "zai":
		return "glm-5.3"
	case "deepseek":
		return "deepseek-v4-flash"
	case "volcengine":
		return "doubao-seed-2-1-pro-260628"
	case "moonshot":
		return "kimi-k3"
	case "aliyun", "aliyun_bailian":
		return "qwen3.8-flash"
	case "tencentcloud":
		return "hy3"
	case "siliconflow":
		return "deepseek-ai/DeepSeek-V4-Flash"
	default:
		return "gpt-6.1-sol"
	}
}

// NewService builds the configured LLM service. MockService is returned ONLY
// when UseMock is true; a missing API key otherwise fails loudly.
func NewService(params FactoryParams) (Service, error) {
	if params.UseMock {
		model := params.Model
		if model == "" {
			model = "mock-model"
		}
		return NewMockService(model), nil
	}
	if params.APIKey == "" {
		return nil, APIKeyMissingError
	}

	provider := strings.ToLower(strings.TrimSpace(params.ProviderType))
	if provider == "" {
		provider = "openai"
	}
	model := params.Model
	if model == "" {
		model = DefaultModel(provider)
	}

	var baseURL string
	switch provider {
	case "openai_native":
		baseURL = openAIBaseURL
	case "google":
		baseURL = GoogleOpenAIBase(params.APIBase)
	default:
		if params.APIBase != "" {
			baseURL = params.APIBase
		} else {
			baseURL = DefaultBaseURL(provider)
		}
	}

	attempts := params.RetryAttempts
	if attempts <= 0 {
		attempts = 3
	}
	baseDelay := params.RetryBaseDelay
	if baseDelay <= 0 {
		baseDelay = time.Second
	}
	maxDelay := params.RetryMaxDelay
	if maxDelay <= 0 {
		maxDelay = 8 * time.Second
	}
	testTimeout := params.TestTimeout
	if testTimeout <= 0 {
		testTimeout = 10 * time.Second
	}

	return &apiService{
		providerType:      provider,
		apiKey:            params.APIKey,
		baseURL:           strings.TrimRight(baseURL, "/"),
		model:             model,
		sendStreamOptions: provider != "google",
		skipTemperature:   provider == "openai_native" && SkipsOpenAITemperature(model),
		retryAttempts:     attempts,
		retryBaseDelay:    baseDelay,
		retryMaxDelay:     maxDelay,
		testTimeout:       testTimeout,
		client:            &http.Client{},
	}, nil
}

type apiService struct {
	providerType      string
	apiKey            string
	baseURL           string
	model             string
	sendStreamOptions bool
	skipTemperature   bool
	retryAttempts     int
	retryBaseDelay    time.Duration
	retryMaxDelay     time.Duration
	testTimeout       time.Duration
	client            *http.Client
}

func (s *apiService) Model() string {
	return s.model
}

func (s *apiService) chatEndpoint() string {
	return s.baseURL + "/chat/completions"
}

func (s *apiService) requestMessages(opts ChatOptions) []Message {
	messages := make([]Message, 0, len(opts.Messages)+1)
	if opts.SystemPrompt != "" {
		messages = append(messages, Message{Role: "system", Content: opts.SystemPrompt})
	}
	messages = append(messages, opts.Messages...)
	return messages
}

func (s *apiService) buildPayload(opts ChatOptions, stream bool) map[string]any {
	payload := map[string]any{
		"model":    s.model,
		"messages": s.requestMessages(opts),
		"stream":   stream,
	}
	if !s.skipTemperature {
		temperature := 0.7
		if opts.Temperature != nil {
			temperature = *opts.Temperature
		}
		payload["temperature"] = temperature
	}
	maxTokens := 2000
	if opts.MaxTokens != nil {
		maxTokens = *opts.MaxTokens
	}
	payload["max_tokens"] = maxTokens
	if stream && s.sendStreamOptions {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	return payload
}

func (s *apiService) doJSON(ctx context.Context, method, endpoint string, body []byte) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, ClassifyError(err, 0)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.apiKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, ClassifyError(err, 0)
	}
	defer resp.Body.Close()
	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, ClassifyError(readErr, 0)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, responseError(resp, responseBody)
	}
	return responseBody, nil
}

func responseError(resp *http.Response, body []byte) *LLMError {
	detail := strings.TrimSpace(string(body))
	message := resp.Status
	if detail != "" {
		message = resp.Status + ": " + detail
	}
	return ClassifyError(fmt.Errorf("%s", message), resp.StatusCode)
}

func (s *apiService) retryDelay(attempt int) time.Duration {
	delayCap := s.retryBaseDelay
	for i := 1; i < attempt; i++ {
		if delayCap >= s.retryMaxDelay {
			delayCap = s.retryMaxDelay
			break
		}
		delayCap *= 2
	}
	if delayCap > s.retryMaxDelay {
		delayCap = s.retryMaxDelay
	}
	jitterMax := time.Duration(float64(delayCap) * 0.1)
	if jitterMax < time.Millisecond {
		jitterMax = time.Millisecond
	}
	return delayCap + time.Duration(rand.Float64()*float64(jitterMax))
}

func retryOperation[T any](ctx context.Context, s *apiService, name string, op func(context.Context) (T, error)) (T, error) {
	var zero T
	var lastErr error
	for attempt := 1; attempt <= s.retryAttempts; attempt++ {
		if ctx.Err() != nil {
			return zero, ClassifyError(ctx.Err(), 0)
		}
		result, err := op(ctx)
		if err == nil {
			return result, nil
		}
		classified := ClassifyError(err, 0)
		lastErr = classified
		if !IsRetryable(classified) || attempt >= s.retryAttempts {
			return zero, classified
		}
		if ctx.Err() != nil {
			return zero, ClassifyError(ctx.Err(), 0)
		}
		delay := s.retryDelay(attempt)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return zero, ClassifyError(ctx.Err(), 0)
		case <-timer.C:
		}
	}
	if lastErr != nil {
		return zero, lastErr
	}
	return zero, &LLMError{Code: CodeProviderUnavailable, Message: name + " failed without an error"}
}

type usageJSON struct {
	PromptTokens     *int `json:"prompt_tokens"`
	CompletionTokens *int `json:"completion_tokens"`
	TotalTokens      *int `json:"total_tokens"`
}

func parseUsage(raw *usageJSON) *Usage {
	if raw == nil {
		return nil
	}
	if raw.PromptTokens == nil || raw.CompletionTokens == nil || raw.TotalTokens == nil {
		return nil
	}
	return &Usage{
		PromptTokens:     *raw.PromptTokens,
		CompletionTokens: *raw.CompletionTokens,
		TotalTokens:      *raw.TotalTokens,
	}
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content *string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage *usageJSON `json:"usage"`
}

func (s *apiService) ChatCompletion(ctx context.Context, opts ChatOptions) (string, *Usage, error) {
	payload := s.buildPayload(opts, false)
	body, err := json.Marshal(payload)
	if err != nil {
		return "", nil, ClassifyError(err, 0)
	}
	endpoint := s.chatEndpoint()
	data, err := retryOperation(ctx, s, "chat request", func(ctx context.Context) ([]byte, error) {
		return s.doJSON(ctx, http.MethodPost, endpoint, body)
	})
	if err != nil {
		return "", nil, err
	}
	var response chatResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return "", nil, ClassifyError(fmt.Errorf("invalid response: %w", err), 0)
	}
	usage := parseUsage(response.Usage)
	reply := ""
	if len(response.Choices) > 0 && response.Choices[0].Message.Content != nil {
		reply = *response.Choices[0].Message.Content
	}
	return reply, usage, nil
}

func (s *apiService) TestConnection(ctx context.Context) error {
	payload := map[string]any{
		"model":      s.model,
		"messages":   []Message{{Role: "user", Content: "Hello"}},
		"max_tokens": 5,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return ClassifyError(err, 0)
	}
	callCtx := ctx
	var cancel context.CancelFunc
	if s.testTimeout > 0 {
		callCtx, cancel = context.WithTimeout(ctx, s.testTimeout)
		defer cancel()
	}
	_, err = s.doJSON(callCtx, http.MethodPost, s.chatEndpoint(), body)
	return err
}

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *usageJSON `json:"usage"`
}

func (s *apiService) StreamChatCompletion(ctx context.Context, opts ChatOptions) (<-chan StreamEvent, error) {
	payload := s.buildPayload(opts, true)
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, ClassifyError(err, 0)
	}
	endpoint := s.chatEndpoint()
	resp, err := retryOperation(ctx, s, "chat stream request", func(ctx context.Context) (*http.Response, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if reqErr != nil {
			return nil, ClassifyError(reqErr, 0)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		if s.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+s.apiKey)
		}
		response, doErr := s.client.Do(req)
		if doErr != nil {
			return nil, ClassifyError(doErr, 0)
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			responseBody, _ := io.ReadAll(response.Body)
			response.Body.Close()
			return nil, responseError(response, responseBody)
		}
		return response, nil
	})
	if err != nil {
		return nil, err
	}

	ch := make(chan StreamEvent, 64)
	go s.consumeStream(ctx, resp, ch)
	return ch, nil
}

func (s *apiService) consumeStream(ctx context.Context, resp *http.Response, ch chan<- StreamEvent) {
	defer close(ch)
	defer resp.Body.Close()
	start := time.Now()
	send := func(event StreamEvent) bool {
		select {
		case ch <- event:
			return true
		case <-ctx.Done():
			return false
		}
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var usage *Usage
	emittedThinking := false
	thinkingDone := false
	realContentStarted := false

	emitThinkingDone := func() bool {
		if emittedThinking && !thinkingDone {
			thinkingDone = true
			return send(StreamEvent{
				Type:    "thinking_done",
				Elapsed: time.Since(start).Seconds(),
			})
		}
		return true
	}

	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}
		line := strings.TrimRight(scanner.Text(), "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			break
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			if ctx.Err() != nil {
				return
			}
			_ = send(StreamEvent{
				Type:    "error",
				Elapsed: time.Since(start).Seconds(),
				Err:     ClassifyError(fmt.Errorf("invalid stream chunk: %w", err), 0),
			})
			return
		}
		if chunk.Usage != nil {
			if parsed := parseUsage(chunk.Usage); parsed != nil {
				usage = parsed
			}
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		delta := chunk.Choices[0].Delta
		if delta.ReasoningContent != nil && *delta.ReasoningContent != "" {
			emittedThinking = true
			if !send(StreamEvent{
				Type:    "thinking",
				Content: *delta.ReasoningContent,
				Elapsed: time.Since(start).Seconds(),
			}) {
				return
			}
		}
		if delta.Content != nil && *delta.Content != "" {
			content := *delta.Content
			if !realContentStarted && strings.TrimSpace(content) != "" {
				realContentStarted = true
				if emittedThinking && !thinkingDone {
					if !emitThinkingDone() {
						return
					}
				}
			}
			if !send(StreamEvent{
				Type:    "content",
				Content: content,
				Elapsed: time.Since(start).Seconds(),
			}) {
				return
			}
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return
		}
		_ = send(StreamEvent{
			Type:    "error",
			Elapsed: time.Since(start).Seconds(),
			Err:     ClassifyError(err, 0),
		})
		return
	}
	if emittedThinking && !thinkingDone {
		if !emitThinkingDone() {
			return
		}
	}
	_ = send(StreamEvent{
		Type:    "done",
		Elapsed: time.Since(start).Seconds(),
		Usage:   usage,
	})
}

// ListModels queries GET <baseURL>/models and filters by provider prefixes.
func ListModels(ctx context.Context, providerType, apiKey, baseURL string) ([]string, error) {
	provider := strings.ToLower(strings.TrimSpace(providerType))
	base := strings.TrimSpace(baseURL)
	if base == "" {
		base = DefaultBaseURL(provider)
		if provider == "google" {
			base = GoogleOpenAIBase(base)
		}
	}
	endpoint := strings.TrimRight(base, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := strings.TrimSpace(string(body))
		if detail != "" {
			return nil, fmt.Errorf("%s from %s: %s", resp.Status, endpoint, detail)
		}
		return nil, fmt.Errorf("%s from %s", resp.Status, endpoint)
	}
	var decoded struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, err
	}
	var prefixes []string
	switch provider {
	case "openai_native":
		prefixes = []string{"gpt-", "o1", "o3", "o4", "chatgpt-"}
	case "google":
		prefixes = []string{"gemini-"}
	case "deepseek":
		prefixes = []string{"deepseek-"}
	}
	models := make([]string, 0, len(decoded.Data))
	for _, item := range decoded.Data {
		if item.ID == "" {
			continue
		}
		if len(prefixes) > 0 {
			matched := false
			for _, prefix := range prefixes {
				if strings.HasPrefix(item.ID, prefix) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		models = append(models, item.ID)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(models)))
	return models, nil
}
