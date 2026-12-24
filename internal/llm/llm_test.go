package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClassifyErrorCodes(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{errors.New("Unauthorized"), 401, CodeAPIKeyInvalid},
		{errors.New("invalid api key supplied"), 0, CodeAPIKeyInvalid},
		{errors.New("model not found: foo"), 0, CodeModelNotFound},
		{errors.New("not found"), 404, CodeModelNotFound},
		{errors.New("rate limit exceeded"), 0, CodeProviderRateLimited},
		{errors.New("quota exhausted"), 0, CodeProviderRateLimited},
		{errors.New("too many requests"), 429, CodeProviderRateLimited},
		{errors.New("connection reset by peer"), 0, CodeProviderUnavailable},
		{errors.New("upstream timed out"), 0, CodeProviderUnavailable},
		{context.DeadlineExceeded, 0, CodeProviderUnavailable},
		{errors.New("server error"), 503, CodeProviderUnavailable},
		{errors.New("bad request"), 400, CodeProviderError},
	}
	for _, tc := range cases {
		classified := ClassifyError(tc.err, tc.status)
		if classified.Code != tc.code {
			t.Errorf("ClassifyError(%v, %d) = %s, want %s", tc.err, tc.status, classified.Code, tc.code)
		}
	}
	if !IsRetryable(ClassifyError(errors.New("rate limit"), 0)) {
		t.Fatal("rate limit should be retryable")
	}
	if !IsRetryable(ClassifyError(errors.New("timeout"), 0)) {
		t.Fatal("timeout should be retryable")
	}
	if IsRetryable(ClassifyError(errors.New("bad request"), 400)) {
		t.Fatal("400 should not be retryable")
	}
	if IsRetryable(nil) {
		t.Fatal("nil should not be retryable")
	}
}

func TestNewServiceDefaultsAndMissingKey(t *testing.T) {
	expected := map[string]struct {
		model string
		base  string
	}{
		"openai_native":  {"gpt-6.1-sol", "https://api.openai.com/v1"},
		"google":         {"gemini-3.8-flash", GoogleOpenAIBaseURL},
		"anthropic":      {"claude-sonnet-5-5", "https://api.anthropic.com/v1"},
		"xai":            {"grok-4.7", "https://api.x.ai/v1"},
		"openrouter":     {"openai/gpt-6.1-sol", "https://openrouter.ai/api/v1"},
		"zai":            {"glm-5.3", "https://api.z.ai/v1"},
		"deepseek":       {"deepseek-v4-flash", "https://api.deepseek.com/v1"},
		"volcengine":     {"doubao-seed-2-1-pro-260628", "https://ark.cn-beijing.volces.com/api/v3"},
		"moonshot":       {"kimi-k3", "https://api.moonshot.cn/v1"},
		"aliyun":         {"qwen3.8-flash", "https://dashscope.aliyuncs.com/compatible-mode/v1"},
		"aliyun_bailian": {"qwen3.8-flash", "https://dashscope.aliyuncs.com/compatible-mode/v1"},
		"siliconflow":    {"deepseek-ai/DeepSeek-V4-Flash", "https://api.siliconflow.cn/v1"},
		"tencentcloud":   {"hy3", "https://api.hunyuan.cloud.tencent.com/v1"},
		"openai":         {"gpt-6.1-sol", "https://api.openai.com/v1"},
	}
	for provider, want := range expected {
		svc, err := NewService(FactoryParams{ProviderType: provider, APIKey: "k"})
		if err != nil {
			t.Fatalf("%s: %v", provider, err)
		}
		api := svc.(*apiService)
		if svc.Model() != want.model {
			t.Errorf("%s model = %q, want %q", provider, svc.Model(), want.model)
		}
		if api.baseURL != want.base {
			t.Errorf("%s base = %q, want %q", provider, api.baseURL, want.base)
		}
	}

	if _, err := NewService(FactoryParams{ProviderType: "moonshot"}); err == nil {
		t.Fatal("missing API key must error")
	} else {
		var le *LLMError
		if !errors.As(err, &le) || le.Code != CodeAPIKeyMissing {
			t.Fatalf("missing key err = %v", err)
		}
		if !strings.Contains(err.Error(), "api_key required") {
			t.Fatalf("message = %q", err.Error())
		}
		if !errors.Is(err, APIKeyMissingError) {
			t.Fatal("errors.Is should match APIKeyMissingError")
		}
	}

	mock, err := NewService(FactoryParams{UseMock: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := mock.(*MockService); !ok || mock.Model() != "mock-model" {
		t.Fatalf("mock = %T %q", mock, mock.Model())
	}

	native, _ := NewService(FactoryParams{ProviderType: "openai_native", APIKey: "k", APIBase: "https://proxy.example/v1", Model: "o3-mini"})
	api := native.(*apiService)
	if api.baseURL != "https://api.openai.com/v1" {
		t.Fatalf("openai_native base = %q", api.baseURL)
	}
	if !api.skipTemperature {
		t.Fatal("o3-mini should skip temperature")
	}

	for _, base := range []string{
		"https://generativelanguage.googleapis.com/v1beta",
		"https://generativelanguage.googleapis.com/v1beta/",
		"https://generativelanguage.googleapis.com/v1beta/openai",
		"https://generativelanguage.googleapis.com/v1beta/openai/",
		"",
	} {
		svc, _ := NewService(FactoryParams{ProviderType: "google", APIKey: "k", APIBase: base})
		if got := svc.(*apiService).baseURL; got != GoogleOpenAIBaseURL {
			t.Errorf("google base for %q = %q", base, got)
		}
	}
}

func TestMockServiceResponses(t *testing.T) {
	ctx := context.Background()
	mock := NewMockService("test-model")
	if mock.Model() != "test-model" {
		t.Fatalf("model = %q", mock.Model())
	}
	if err := mock.TestConnection(ctx); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		msg    string
		system string
		want   string
	}{
		{"", "", "您好！有什么可以帮助您的吗？"},
		{"你好", "", "我是AI助手，您好！很高兴为您服务。"},
		{"hello", "你是小唯", "我是小唯，您好！很高兴为您服务。"},
		{"测试", "", "我是AI助手，这是一个测试环境的模拟回复。RAG检索功能正常工作，但LLM使用的是Mock服务。"},
		{"有个问题", "", "我是AI助手，我收到了您的问题。在生产环境中，我会根据知识库内容为您提供详细答案。"},
		{"谢谢", "", "我是AI助手，不客气！如果还有其他问题，请随时提问。"},
	}
	for _, tc := range cases {
		reply, usage, err := mock.ChatCompletion(ctx, ChatOptions{
			Messages:     []Message{{Role: "user", Content: tc.msg}},
			SystemPrompt: tc.system,
		})
		if err != nil || usage != nil {
			t.Fatalf("ChatCompletion(%q) err=%v usage=%v", tc.msg, err, usage)
		}
		if reply != tc.want {
			t.Errorf("reply(%q) = %q, want %q", tc.msg, reply, tc.want)
		}
	}
	reply, _, _ := mock.ChatCompletion(ctx, ChatOptions{Messages: []Message{{Role: "user", Content: "<script>"}}})
	if !strings.Contains(reply, "&lt;script&gt;") {
		t.Fatalf("escaped reply = %q", reply)
	}

	ch, err := mock.StreamChatCompletion(ctx, ChatOptions{Messages: []Message{{Role: "user", Content: "你好"}}})
	if err != nil {
		t.Fatal(err)
	}
	var combined strings.Builder
	sawDone := false
	for ev := range ch {
		switch ev.Type {
		case "content":
			combined.WriteString(ev.Content)
		case "done":
			sawDone = true
		default:
			t.Fatalf("unexpected event %+v", ev)
		}
	}
	if !sawDone || combined.String() != "我是AI助手，您好！很高兴为您服务。" {
		t.Fatalf("stream = %q done=%v", combined.String(), sawDone)
	}
}

func TestChatCompletionRequestAndUsage(t *testing.T) {
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "bad path", http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&captured)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "answer"}}},
			"usage":   map[string]any{"prompt_tokens": 2, "completion_tokens": 3, "total_tokens": 5},
		})
	}))
	defer server.Close()

	svc, err := NewService(FactoryParams{
		ProviderType: "openai", APIKey: "secret", APIBase: server.URL + "/v1", Model: "test-model",
		RetryAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	temp := 0.2
	maxTokens := 128
	reply, usage, err := svc.ChatCompletion(context.Background(), ChatOptions{
		Messages:     []Message{{Role: "user", Content: "hi"}},
		SystemPrompt: "be nice",
		Temperature:  &temp,
		MaxTokens:    &maxTokens,
	})
	if err != nil {
		t.Fatalf("ChatCompletion: %v", err)
	}
	if reply != "answer" {
		t.Fatalf("reply = %q", reply)
	}
	if usage == nil || usage.PromptTokens != 2 || usage.CompletionTokens != 3 || usage.TotalTokens != 5 {
		t.Fatalf("usage = %+v", usage)
	}
	if captured["model"] != "test-model" || captured["stream"] != false {
		t.Fatalf("payload = %v", captured)
	}
	if captured["temperature"] != 0.2 || captured["max_tokens"] != float64(128) {
		t.Fatalf("payload params = %v", captured)
	}
	msgs := captured["messages"].([]any)
	if len(msgs) != 2 || msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("messages = %v", msgs)
	}

	// OpenAI native reasoning model omits temperature.
	var nativePayload map[string]any
	nativeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&nativePayload)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "ok"}}},
		})
	}))
	defer nativeServer.Close()
	native, err := NewService(FactoryParams{
		ProviderType: "openai_native", APIKey: "k", Model: "o3-mini", RetryAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Point the internal service at the test server while keeping native flags.
	native.(*apiService).baseURL = nativeServer.URL
	_, _, err = native.ChatCompletion(context.Background(), ChatOptions{
		Messages: []Message{{Role: "user", Content: "hi"}}, Temperature: &temp,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := nativePayload["temperature"]; exists {
		t.Fatalf("o3 payload should omit temperature: %v", nativePayload)
	}
	if nativePayload["max_tokens"] != float64(2000) {
		t.Fatalf("default max_tokens = %v", nativePayload["max_tokens"])
	}
}

func TestStreamChatCompletionContentValidationAndUsage(t *testing.T) {
	var payload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		lines := []string{
			`: keepalive`,
			`data: {"choices":[{"delta":{"reasoning_content":"think "}}]}`,
			`data: {"choices":[{"delta":{"reasoning_content":"more"}}]}`,
			`data: {"choices":[{"delta":{"content":"Hello"}}]}`,
			`data: {"choices":[{"delta":{"content":" world"}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":4,"completion_tokens":5,"total_tokens":9}}`,
			`data: [DONE]`,
		}
		for _, line := range lines {
			_, _ = io.WriteString(w, line+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer server.Close()

	svc, err := NewService(FactoryParams{
		ProviderType: "openai", APIKey: "k", APIBase: server.URL, Model: "m", RetryAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := svc.StreamChatCompletion(context.Background(), ChatOptions{
		Messages: []Message{{Role: "user", Content: "hi"}},
		Stream:   true,
	})
	if err != nil {
		t.Fatalf("StreamChatCompletion: %v", err)
	}
	types := make([]string, 0)
	var content strings.Builder
	var done *StreamEvent
	for ev := range ch {
		types = append(types, ev.Type)
		if ev.Type == "content" {
			content.WriteString(ev.Content)
		}
		if ev.Type == "done" {
			copied := ev
			done = &copied
		}
		if ev.Type == "error" {
			t.Fatalf("stream error: %v", ev.Err)
		}
	}
	if content.String() != "Hello world" {
		t.Fatalf("content = %q", content.String())
	}
	if len(types) != 6 ||
		types[0] != "thinking" || types[1] != "thinking" ||
		types[2] != "thinking_done" || types[3] != "content" ||
		types[4] != "content" || types[5] != "done" {
		t.Fatalf("event types = %v", types)
	}
	if done == nil || done.Usage == nil || done.Usage.TotalTokens != 9 {
		t.Fatalf("done = %+v", done)
	}
	if payload["stream"] != true {
		t.Fatalf("stream payload = %v", payload)
	}
	if opts, ok := payload["stream_options"].(map[string]any); !ok || opts["include_usage"] != true {
		t.Fatalf("stream_options = %v", payload["stream_options"])
	}

	// Google omits stream_options.
	var googlePayload map[string]any
	googleServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&googlePayload)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer googleServer.Close()
	google, _ := NewService(FactoryParams{ProviderType: "google", APIKey: "k", APIBase: googleServer.URL, RetryAttempts: 1})
	ch, err = google.StreamChatCompletion(context.Background(), ChatOptions{Messages: []Message{{Role: "user", Content: "hi"}}, Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	for range ch {
	}
	if _, exists := googlePayload["stream_options"]; exists {
		t.Fatalf("google payload should omit stream_options: %v", googlePayload)
	}
}

func TestStreamRetriesTransientBeforeFirstChunk(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n < 3 {
			http.Error(w, "rate limit", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	svc, _ := NewService(FactoryParams{
		ProviderType: "openai", APIKey: "k", APIBase: server.URL, Model: "m",
		RetryAttempts: 3, RetryBaseDelay: time.Millisecond, RetryMaxDelay: 2 * time.Millisecond,
	})
	ch, err := svc.StreamChatCompletion(context.Background(), ChatOptions{
		Messages: []Message{{Role: "user", Content: "hi"}}, Stream: true,
	})
	if err != nil {
		t.Fatalf("StreamChatCompletion: %v", err)
	}
	var content strings.Builder
	for ev := range ch {
		if ev.Type == "content" {
			content.WriteString(ev.Content)
		}
		if ev.Type == "error" {
			t.Fatalf("error event: %v", ev.Err)
		}
	}
	if content.String() != "ok" || atomic.LoadInt32(&calls) != 3 {
		t.Fatalf("content=%q calls=%d", content.String(), calls)
	}

	// Exhausted retries surface a classified synchronous error.
	var failCalls int32
	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&failCalls, 1)
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	defer failServer.Close()
	failSvc, _ := NewService(FactoryParams{
		ProviderType: "openai", APIKey: "k", APIBase: failServer.URL, Model: "m",
		RetryAttempts: 2, RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond,
	})
	_, err = failSvc.StreamChatCompletion(context.Background(), ChatOptions{Messages: []Message{{Role: "user", Content: "hi"}}})
	var le *LLMError
	if !errors.As(err, &le) || le.Code != CodeProviderUnavailable || atomic.LoadInt32(&failCalls) != 2 {
		t.Fatalf("fail err=%v calls=%d", err, failCalls)
	}
}

func TestNonRetryableStreamError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid api key", http.StatusUnauthorized)
	}))
	defer server.Close()
	svc, _ := NewService(FactoryParams{
		ProviderType: "openai", APIKey: "k", APIBase: server.URL, Model: "m",
		RetryAttempts: 2, RetryBaseDelay: time.Millisecond, RetryMaxDelay: time.Millisecond,
	})
	_, err := svc.StreamChatCompletion(context.Background(), ChatOptions{Messages: []Message{{Role: "user", Content: "hi"}}})
	var le *LLMError
	if !errors.As(err, &le) || le.Code != CodeAPIKeyInvalid || le.StatusCode != 401 {
		t.Fatalf("err = %#v", err)
	}
}

func TestTestConnectionRequest(t *testing.T) {
	var payload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&payload)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": "hi"}}},
		})
	}))
	defer server.Close()
	svc, _ := NewService(FactoryParams{
		ProviderType: "openai", APIKey: "k", APIBase: server.URL, Model: "m",
		TestTimeout: time.Second,
	})
	if err := svc.TestConnection(context.Background()); err != nil {
		t.Fatalf("TestConnection: %v", err)
	}
	if payload["model"] != "m" || payload["max_tokens"] != float64(5) {
		t.Fatalf("payload = %v", payload)
	}
	if _, ok := payload["stream"]; ok {
		t.Fatalf("TestConnection should omit stream: %v", payload)
	}
	msgs := payload["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["content"] != "Hello" {
		t.Fatalf("messages = %v", msgs)
	}
}

func TestListModels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "bad request", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "gpt-4o"}, {"id": "o3-mini"}, {"id": "chatgpt-4o-latest"},
				{"id": "o1-preview"}, {"id": "text-embedding-3-small"}, {"id": "o4-mini"},
			},
		})
	}))
	defer server.Close()
	models, err := ListModels(context.Background(), "openai_native", "k", server.URL+"/v1")
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	expected := []string{"o4-mini", "o3-mini", "o1-preview", "gpt-4o", "chatgpt-4o-latest"}
	if fmt.Sprint(models) != fmt.Sprint(expected) {
		t.Fatalf("models = %v, want %v", models, expected)
	}

	// Google filters gemini- only.
	googleServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "gemini-2.5-pro"}, {"id": "gemma-3"}, {"id": "gemini-2.5-flash"},
			},
		})
	}))
	defer googleServer.Close()
	models, err = ListModels(context.Background(), "google", "k", googleServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(models) != fmt.Sprint([]string{"gemini-2.5-pro", "gemini-2.5-flash"}) {
		t.Fatalf("google models = %v", models)
	}

	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer failServer.Close()
	if _, err := ListModels(context.Background(), "deepseek", "k", failServer.URL); err == nil ||
		!strings.Contains(err.Error(), "401 Unauthorized") {
		t.Fatalf("list error = %v", err)
	}
}
