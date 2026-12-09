package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

// SDKSender sends messages with the official Feishu Go SDK.
type SDKSender struct{ Client *lark.Client }

// SDKHistorySource reads recent text messages from a Feishu group. The bot
// needs tenant-level message history permission for this API. Logger is
// optional and receives metadata only (never message contents).
// It makes permission/API failures diagnosable in production logs.
type SDKHistorySource struct {
	Client *lark.Client
	Logger *log.Logger
}

func (s SDKHistorySource) LoadGroupHistory(ctx context.Context, chatID string, limit int) ([]HistoryEntry, error) {
	if s.Client == nil || strings.TrimSpace(chatID) == "" || limit <= 0 {
		return nil, nil
	}
	req := larkim.NewListMessageReqBuilder().
		ContainerIdType("chat").
		ContainerId(chatID).
		PageSize(limit).
		SortType("ByCreateTimeDesc").
		WithSenderName(true).
		Build()
	result, err := s.Client.Im.Message.List(ctx, req)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Printf("Feishu history list failed: chat_id=%s err=%v", chatID, err)
		}
		return nil, fmt.Errorf("feishu: list group messages: %w", err)
	}
	if result == nil || !result.Success() {
		if result == nil {
			if s.Logger != nil {
				s.Logger.Printf("Feishu history list returned empty response: chat_id=%s", chatID)
			}
			return nil, fmt.Errorf("feishu: list group messages: empty response")
		}
		if s.Logger != nil {
			s.Logger.Printf("Feishu history list rejected: chat_id=%s code=%d message=%s", chatID, result.Code, result.Msg)
		}
		return nil, fmt.Errorf("feishu: list group messages: code=%d message=%s request_id=%s", result.Code, result.Msg, result.RequestId())
	}
	if result.Data == nil {
		if s.Logger != nil {
			s.Logger.Printf("Feishu history list returned no data: chat_id=%s", chatID)
		}
		return nil, nil
	}
	entries := make([]HistoryEntry, 0, len(result.Data.Items))
	// The API returns newest first; reverse so the prompt reads chronologically.
	for i := len(result.Data.Items) - 1; i >= 0; i-- {
		m := result.Data.Items[i]
		if m == nil || boolValue(m.Deleted) || !strings.EqualFold(stringValue(m.MsgType), string(larkim.MsgTypeText)) || m.Body == nil {
			continue
		}
		var body struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(stringValue(m.Body.Content)), &body) != nil {
			continue
		}
		text := cleanFeishuText(body.Text, sdkHistoryMentions(m.Mentions))
		if text == "" {
			continue
		}
		senderID, senderName := "", ""
		if m.Sender != nil {
			senderID = stringValue(m.Sender.Id)
			senderName = stringValue(m.Sender.SenderName)
		}
		entries = append(entries, HistoryEntry{ID: stringValue(m.MessageId), SenderID: senderID, SenderName: senderName, Text: text})
	}
	if s.Logger != nil {
		s.Logger.Printf("Feishu history loaded: chat_id=%s api_items=%d text_items=%d", chatID, len(result.Data.Items), len(entries))
	}
	return entries, nil
}

func sdkHistoryMentions(mentions []*larkim.Mention) []Mention {
	result := make([]Mention, 0, len(mentions))
	for _, mention := range mentions {
		if mention == nil {
			continue
		}
		result = append(result, Mention{Key: stringValue(mention.Key), Name: stringValue(mention.Name), Type: stringValue(mention.IdType), ID: stringValue(mention.Id)})
	}
	return result
}

func boolValue(value *bool) bool { return value != nil && *value }

func (s SDKSender) SendText(ctx context.Context, chatID, text string) error {
	content, err := textContent(text)
	if err != nil {
		return err
	}
	resp, err := s.Client.Im.Message.Create(ctx, larkim.NewCreateMessageReqBuilder().
		ReceiveIdType("chat_id").
		Body(larkim.NewCreateMessageReqBodyBuilder().
			ReceiveId(chatID).
			MsgType(larkim.MsgTypeText).
			Content(content).
			Build()).
		Build())
	if err != nil {
		return fmt.Errorf("feishu: send message: %w", err)
	}
	if resp == nil {
		return fmt.Errorf("feishu: send message: empty response")
	}
	if !resp.Success() {
		return fmt.Errorf("feishu: send message: code=%d message=%s request_id=%s", resp.Code, resp.Msg, resp.RequestId())
	}
	return nil
}

func (s SDKSender) ReplyText(ctx context.Context, messageID, text string) error {
	content, err := textContent(text)
	if err != nil {
		return err
	}
	resp, err := s.Client.Im.Message.Reply(ctx, larkim.NewReplyMessageReqBuilder().
		MessageId(messageID).
		Body(larkim.NewReplyMessageReqBodyBuilder().
			MsgType(larkim.MsgTypeText).
			Content(content).
			Build()).
		Build())
	if err != nil {
		return fmt.Errorf("feishu: reply message: %w", err)
	}
	if resp == nil {
		return fmt.Errorf("feishu: reply message: empty response")
	}
	if !resp.Success() {
		return fmt.Errorf("feishu: reply message: code=%d message=%s request_id=%s", resp.Code, resp.Msg, resp.RequestId())
	}
	return nil
}

// StartLongConnection receives im.message.receive_v1 events until ctx is cancelled.
func StartLongConnection(ctx context.Context, appID, appSecret string, chatAgent ChatAgent, logger *log.Logger) error {
	if appID == "" || appSecret == "" {
		return fmt.Errorf("feishu: FEISHU_APP_ID and FEISHU_APP_SECRET are required")
	}
	if chatAgent == nil {
		return fmt.Errorf("feishu: agent is required")
	}
	if logger == nil {
		logger = log.Default()
	}

	client := lark.NewClient(appID, appSecret)
	bot := &Bot{Agent: chatAgent, Sender: SDKSender{Client: client}, History: NewGroupHistory(defaultGroupHistoryLimit), HistorySource: SDKHistorySource{Client: client, Logger: logger}, Logger: logger}
	eventHandler := dispatcher.NewEventDispatcher("", "").
		OnP2MessageReceiveV1(func(eventCtx context.Context, event *larkim.P2MessageReceiveV1) error {
			return bot.handleSDKEvent(eventCtx, event, logger)
		})

	wsClient := larkws.NewClient(appID, appSecret,
		larkws.WithEventHandler(eventHandler),
		larkws.WithLogLevel(larkcore.LogLevelInfo),
	)
	logger.Printf("Feishu bot long connection starting")
	err := wsClient.Start(ctx)
	drainCtx, cancel := context.WithTimeout(context.Background(), ShutdownGrace)
	defer cancel()
	if drainErr := bot.Shutdown(drainCtx); drainErr != nil {
		logger.Printf("feishu: in-flight messages did not finish within %v; cancelled them", ShutdownGrace)
	}
	return err
}

// ShutdownGrace is how long StartLongConnection waits for messages that are
// being answered when the connection stops.
const ShutdownGrace = 30 * time.Second

// handleSDKEvent converts an im.message.receive_v1 event and handles it. Only
// metadata is logged, never message contents.
func (b *Bot) handleSDKEvent(ctx context.Context, event *larkim.P2MessageReceiveV1, logger *log.Logger) error {
	if event == nil || event.Event == nil || event.Event.Message == nil {
		return fmt.Errorf("feishu: received an empty message event")
	}
	message := event.Event.Message
	if message.MessageId == nil || message.ChatId == nil || message.ChatType == nil || message.MessageType == nil || message.Content == nil {
		return fmt.Errorf("feishu: received an incomplete message event")
	}
	if err := b.begin(); err != nil {
		return err
	}
	defer b.inflight.Done()
	ctx, cancel := b.detach(ctx)
	defer cancel()
	mentions := sdkMentions(message.Mentions)
	logger.Printf("Feishu message received: id=%s chat_id=%s chat_type=%s message_type=%s mentions=%d bot_mention=%t", *message.MessageId, *message.ChatId, *message.ChatType, *message.MessageType, len(mentions), botMentionedInContent(*message.Content, mentions, defaultBotName))
	err := b.Handle(ctx, Message{
		ID:       *message.MessageId,
		ChatID:   *message.ChatId,
		ChatType: *message.ChatType,
		Type:     *message.MessageType,
		Content:  *message.Content,
		Mentions: mentions,
		SenderID: sdkSender(event.Event.Sender),
	})
	if err != nil {
		logger.Printf("feishu message %s failed: %v", *message.MessageId, err)
	}
	return err
}

func sdkSender(sender *larkim.EventSender) string {
	if sender == nil || sender.SenderId == nil {
		return ""
	}
	return stringValue(sender.SenderId.OpenId)
}

func sdkMentions(mentions []*larkim.MentionEvent) []Mention {
	if len(mentions) == 0 {
		return nil
	}
	result := make([]Mention, 0, len(mentions))
	for _, mention := range mentions {
		if mention == nil {
			continue
		}
		result = append(result, Mention{
			Key:  stringValue(mention.Key),
			Name: stringValue(mention.Name),
			Type: stringValue(mention.MentionedType),
			ID:   sdkUserID(mention.Id),
		})
	}
	return result
}

func sdkUserID(userID *larkim.UserId) string {
	if userID == nil {
		return ""
	}
	return stringValue(userID.OpenId)
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
