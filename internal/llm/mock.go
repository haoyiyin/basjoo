package llm

import (
	"context"
	"strings"
	"time"
)

// MockService is the explicit test/demo LLM. It is never chosen silently by
// NewService; callers must pass UseMock: true.
type MockService struct {
	model string
}

// NewMockService accepts an optional model name; empty defaults to mock-model.
func NewMockService(model ...string) *MockService {
	name := "mock-model"
	if len(model) > 0 && model[0] != "" {
		name = model[0]
	}
	return &MockService{model: name}
}

func (m *MockService) Model() string {
	if m == nil || m.model == "" {
		return "mock-model"
	}
	return m.model
}

func (m *MockService) TestConnection(ctx context.Context) error {
	return nil
}

func (m *MockService) ChatCompletion(ctx context.Context, opts ChatOptions) (string, *Usage, error) {
	userMessage := lastUserMessage(opts.Messages)
	return m.generateMockResponse(userMessage, opts.SystemPrompt), nil, nil
}

func (m *MockService) StreamChatCompletion(ctx context.Context, opts ChatOptions) (<-chan StreamEvent, error) {
	userMessage := lastUserMessage(opts.Messages)
	reply := m.generateMockResponse(userMessage, opts.SystemPrompt)
	ch := make(chan StreamEvent, 64)
	go func() {
		defer close(ch)
		start := time.Now()
		words := strings.Fields(reply)
		for i, word := range words {
			if i > 0 {
				word = " " + word
			}
			select {
			case ch <- StreamEvent{
				Type:    "content",
				Content: word,
				Elapsed: time.Since(start).Seconds(),
			}:
			case <-ctx.Done():
				return
			}
		}
		select {
		case ch <- StreamEvent{Type: "done", Elapsed: time.Since(start).Seconds()}:
		case <-ctx.Done():
		}
	}()
	return ch, nil
}

func lastUserMessage(messages []Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messages[i].Content
		}
	}
	return ""
}

func pythonHTMLEscape(value string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&#x27;",
	)
	return replacer.Replace(value)
}

func (m *MockService) generateMockResponse(userMessage, systemPrompt string) string {
	if userMessage == "" {
		return "您好！有什么可以帮助您的吗？"
	}
	prefix := "我是AI助手，"
	if strings.Contains(systemPrompt, "小唯") {
		prefix = "我是小唯，"
	}
	lowered := strings.ToLower(userMessage)
	switch {
	case strings.Contains(userMessage, "你好") || strings.Contains(lowered, "hello"):
		return prefix + "您好！很高兴为您服务。"
	case strings.Contains(userMessage, "测试"):
		return prefix + "这是一个测试环境的模拟回复。RAG检索功能正常工作，但LLM使用的是Mock服务。"
	case strings.Contains(userMessage, "问题"):
		return prefix + "我收到了您的问题。在生产环境中，我会根据知识库内容为您提供详细答案。"
	case strings.Contains(userMessage, "谢谢") || strings.Contains(userMessage, "感谢"):
		return prefix + "不客气！如果还有其他问题，请随时提问。"
	default:
		return prefix + "感谢您的提问！\n\n**注意**：当前使用的是Mock LLM服务。要启用真正的AI对话功能，请在.env文件中配置DEEPSEEK_API_KEY，或在系统设置页面配置Agent的API Key。\n\n您的问题是：" + pythonHTMLEscape(userMessage)
	}
}
