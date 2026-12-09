package provider

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

const chatCompletionsPath = "/v1/chat/completions"

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatRequest struct {
	Model         string         `json:"model"`
	Messages      []Message      `json:"messages"`
	Stream        bool           `json:"stream,omitempty"`
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
	Tools         []chatTool     `json:"tools,omitempty"`
}

type chatTool struct {
	Type     string `json:"type"`
	Function Tool   `json:"function"`
}

type chatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage,omitempty"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func (p OpenAICompatible) Chat(ctx context.Context, messages []Message) (ChatResult, error) {
	return p.ChatWithOptions(ctx, messages)
}

func (p OpenAICompatible) ChatWithOptions(ctx context.Context, messages []Message, options ...ChatOptions) (ChatResult, error) {
	if err := p.requireChatConfig(); err != nil {
		return ChatResult{}, err
	}
	body, err := json.Marshal(chatRequest{
		Model:    p.Model,
		Messages: messages,
		Tools:    chatTools(options),
	})
	if err != nil {
		return ChatResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx, cancel := context.WithTimeout(ctx, p.timeout(60*time.Second))
	defer cancel()

	resp, attempts, err := p.post(requestCtx, postRequest{op: "chat", path: chatCompletionsPath, body: body})
	if err != nil {
		return ChatResult{}, err
	}
	data, err := p.readBody(requestCtx, "read chat response", resp.Body, attempts)
	_ = resp.Body.Close()
	if err != nil {
		return ChatResult{}, err
	}

	var result chatResponse
	if err := json.Unmarshal(data, &result); err != nil {
		return ChatResult{}, &Error{Op: "decode chat response", Kind: ErrorResponse, Attempts: attempts, Err: err}
	}
	if result.Error != nil {
		return ChatResult{}, &Error{Op: "chat", Kind: ErrorResponse, Attempts: attempts, Err: errors.New(result.Error.Message)}
	}
	if len(result.Choices) == 0 {
		return ChatResult{}, &Error{Op: "chat", Kind: ErrorResponse, Attempts: attempts, Err: errors.New("response has no choices")}
	}

	choice := result.Choices[0]
	chatResult := ChatResult{
		Content:      choice.Message.Content,
		Model:        result.Model,
		FinishReason: choice.FinishReason,
		ToolCalls:    choice.Message.ToolCalls,
	}
	if result.Usage != nil {
		chatResult.Usage = *result.Usage
	}
	return chatResult, nil
}

func chatTools(options []ChatOptions) []chatTool {
	if len(options) == 0 {
		return nil
	}
	tools := options[0].Tools
	if len(tools) == 0 {
		return nil
	}
	specs := make([]chatTool, 0, len(tools))
	for _, tool := range tools {
		specs = append(specs, chatTool{Type: "function", Function: tool})
	}
	return specs
}
