package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"github.com/cortexgo/cortexgo/internal/agent"
)

// fakeOpenAPI emulates the few Feishu Open API endpoints used by the SDK
// adapters so they can be tested offline.
type fakeOpenAPI struct {
	mu       sync.Mutex
	requests []string
	bodies   []string
	// code, when non-zero, makes message endpoints fail with that API code.
	code    int
	history string
}

func (f *fakeOpenAPI) client(t *testing.T) *lark.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal") {
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","tenant_access_token":"t-test","expire":7200}`)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.bodies = append(f.bodies, string(body))
		code, history := f.code, f.history
		f.mu.Unlock()
		if code != 0 {
			_, _ = io.WriteString(w, `{"code":`+jsonNumber(code)+`,"msg":"denied"}`)
			return
		}
		if r.Method == http.MethodGet && history != "" {
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"has_more":false,"items":`+history+`}}`)
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"message_id":"om_sent"}}`)
	}))
	t.Cleanup(server.Close)
	return lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL), lark.WithEnableTokenCache(false))
}

func jsonNumber(n int) string {
	data, _ := json.Marshal(n)
	return string(data)
}

func TestSDKSenderSendsAndReplies(t *testing.T) {
	api := &fakeOpenAPI{}
	sender := SDKSender{Client: api.client(t)}
	if err := sender.SendText(context.Background(), "oc_chat", "你好 \"quoted\""); err != nil {
		t.Fatal(err)
	}
	if err := sender.ReplyText(context.Background(), "om_1", "回复"); err != nil {
		t.Fatal(err)
	}
	if len(api.requests) != 2 || api.requests[0] != "POST /open-apis/im/v1/messages" || api.requests[1] != "POST /open-apis/im/v1/messages/om_1/reply" {
		t.Fatalf("requests = %v", api.requests)
	}
	var create struct {
		ReceiveID string `json:"receive_id"`
		MsgType   string `json:"msg_type"`
		Content   string `json:"content"`
	}
	if err := json.Unmarshal([]byte(api.bodies[0]), &create); err != nil {
		t.Fatal(err)
	}
	if create.ReceiveID != "oc_chat" || create.MsgType != "text" || create.Content != `{"text":"你好 \"quoted\""}` {
		t.Fatalf("create body = %+v", create)
	}
}

func TestSDKSenderReportsAPIErrors(t *testing.T) {
	api := &fakeOpenAPI{code: 230002}
	sender := SDKSender{Client: api.client(t)}
	if err := sender.SendText(context.Background(), "oc", "x"); err == nil || !strings.Contains(err.Error(), "code=230002") {
		t.Fatalf("send err = %v", err)
	}
	if err := sender.ReplyText(context.Background(), "om", "x"); err == nil || !strings.Contains(err.Error(), "code=230002") {
		t.Fatalf("reply err = %v", err)
	}
}

func TestSDKHistorySourceLoadsChronologicalTextMessages(t *testing.T) {
	api := &fakeOpenAPI{history: `[
		{"message_id":"om_3","msg_type":"text","body":{"content":"{\"text\":\"@_user_1 第三条\"}"},"sender":{"id":"ou_c","sender_name":"丙"},"mentions":[{"key":"@_user_1","id":"ou_a","id_type":"open_id","name":"甲"}]},
		{"message_id":"om_2","msg_type":"image","body":{"content":"{}"}},
		{"message_id":"om_x","msg_type":"text","deleted":true,"body":{"content":"{\"text\":\"撤回\"}"}},
		{"message_id":"om_bad","msg_type":"text","body":{"content":"not json"}},
		{"message_id":"om_empty","msg_type":"text","body":{"content":"{\"text\":\"  \"}"}},
		{"message_id":"om_1","msg_type":"text","body":{"content":"{\"text\":\"第一条\"}"},"sender":{"id":"ou_a"}}
	]`}
	var logs bytes.Buffer
	source := SDKHistorySource{Client: api.client(t), Logger: log.New(&logs, "", 0)}
	entries, err := source.LoadGroupHistory(context.Background(), "oc_group", 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []HistoryEntry{
		{ID: "om_1", SenderID: "ou_a", Text: "第一条"},
		{ID: "om_3", SenderID: "ou_c", SenderName: "丙", Text: "@甲 第三条"},
	}
	if len(entries) != len(want) || entries[0] != want[0] || entries[1] != want[1] {
		t.Fatalf("entries = %#v", entries)
	}
	if !strings.Contains(logs.String(), "api_items=6 text_items=2") || strings.Contains(logs.String(), "第一条") {
		t.Fatalf("logs must contain counts but no message text: %s", logs.String())
	}
	if nothing, err := (SDKHistorySource{}).LoadGroupHistory(context.Background(), "oc", 10); nothing != nil || err != nil {
		t.Fatalf("unconfigured source = %v, %v", nothing, err)
	}
}

func TestSDKHistorySourceReportsRejection(t *testing.T) {
	api := &fakeOpenAPI{code: 99991672}
	var logs bytes.Buffer
	source := SDKHistorySource{Client: api.client(t), Logger: log.New(&logs, "", 0)}
	if _, err := source.LoadGroupHistory(context.Background(), "oc", 5); err == nil || !strings.Contains(err.Error(), "code=99991672") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(logs.String(), "rejected") {
		t.Fatalf("logs = %s", logs.String())
	}
}

func decodeEvent(t *testing.T, payload string) *larkim.P2MessageReceiveV1 {
	t.Helper()
	var event larkim.P2MessageReceiveV1
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		t.Fatal(err)
	}
	return &event
}

func TestHandleSDKEventConvertsMessage(t *testing.T) {
	a := &fakeAgent{result: agent.ChatResult{Content: "**答复**"}}
	sender := &fakeSender{}
	bot := &Bot{Agent: a, Sender: sender, History: NewGroupHistory(0)}
	var logs bytes.Buffer
	event := decodeEvent(t, `{"event":{"sender":{"sender_id":{"open_id":"ou_sender"}},"message":{
		"message_id":"om_1","chat_id":"oc_1","chat_type":"group","message_type":"text",
		"content":"{\"text\":\"@_user_1 secret question\"}",
		"mentions":[{"key":"@_user_1","name":"小龙虾工作助手","mentioned_type":"bot","id":{"open_id":"ou_bot"}}]}}}`)
	if err := bot.handleSDKEvent(context.Background(), event, log.New(&logs, "", 0)); err != nil {
		t.Fatal(err)
	}
	if a.input != "secret question" || len(sender.replied) != 1 || sender.replied[0] != (sentMessage{"om_1", "答复"}) {
		t.Fatalf("input=%q replied=%#v", a.input, sender.replied)
	}
	if !strings.Contains(logs.String(), "bot_mention=true") || strings.Contains(logs.String(), "secret question") {
		t.Fatalf("logs = %s", logs.String())
	}
	if got := bot.History.Recent("oc_1"); len(got) != 1 || got[0].SenderID != "ou_sender" {
		t.Fatalf("history = %#v", got)
	}
}

func TestHandleSDKEventRejectsIncompleteEvents(t *testing.T) {
	bot := &Bot{Agent: &fakeAgent{}, Sender: &fakeSender{}}
	logger := log.New(io.Discard, "", 0)
	for _, event := range []*larkim.P2MessageReceiveV1{
		nil,
		{},
		decodeEvent(t, `{"event":{"message":{"message_id":"om_1"}}}`),
	} {
		if err := bot.handleSDKEvent(context.Background(), event, logger); err == nil {
			t.Fatalf("event %#v accepted", event)
		}
	}
	// Handler errors are logged and returned so the SDK reports failure.
	unconfigured := &Bot{}
	var logs bytes.Buffer
	err := unconfigured.handleSDKEvent(context.Background(), decodeEvent(t, `{"event":{"message":{
		"message_id":"om_2","chat_id":"oc","chat_type":"p2p","message_type":"text","content":"{}"}}}`), log.New(&logs, "", 0))
	if err == nil || !strings.Contains(logs.String(), "om_2 failed") {
		t.Fatalf("err=%v logs=%s", err, logs.String())
	}
}

func TestStartLongConnectionValidatesConfiguration(t *testing.T) {
	ctx := context.Background()
	if err := StartLongConnection(ctx, "", "secret", &fakeAgent{}, nil); err == nil {
		t.Fatal("missing app ID accepted")
	}
	if err := StartLongConnection(ctx, "cli", "secret", nil, nil); err == nil {
		t.Fatal("missing agent accepted")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := StartLongConnection(cancelled, "cli", "secret", &fakeAgent{}, log.New(io.Discard, "", 0)); err == nil {
		t.Fatal("expected the cancelled context error")
	}
}

func TestSDKConversionHelpers(t *testing.T) {
	if sdkSender(nil) != "" || sdkSender(&larkim.EventSender{}) != "" || sdkUserID(nil) != "" {
		t.Fatal("nil helpers must return empty strings")
	}
	if sdkMentions(nil) != nil || len(sdkMentions([]*larkim.MentionEvent{nil})) != 0 {
		t.Fatal("empty mention lists must convert to empty results")
	}
	if len(sdkHistoryMentions([]*larkim.Mention{nil})) != 0 || boolValue(nil) {
		t.Fatal("nil history mentions must be skipped")
	}
}

func TestBotTenantAndConfigurationErrors(t *testing.T) {
	if (&Bot{TenantID: " acme "}).TenantIDOrDefault() != "acme" || (&Bot{}).TenantIDOrDefault() != "feishu" {
		t.Fatal("tenant default")
	}
	bot := &Bot{Agent: &fakeAgent{}, Sender: &fakeSender{}}
	if err := bot.Handle(context.Background(), Message{ChatID: "c"}); err == nil {
		t.Fatal("message without ID accepted")
	}
	sender := &fakeSender{}
	bot = &Bot{Agent: &fakeAgent{}, Sender: sender}
	if err := bot.Handle(context.Background(), Message{ID: "m", ChatID: "c", ChatType: "p2p", Type: "text", Content: "not json"}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 || sender.sent[0].text != unsupportedMessage {
		t.Fatalf("sent = %#v", sender.sent)
	}
	if err := bot.Handle(context.Background(), Message{ID: "g", ChatID: "c", ChatType: "group", Type: "text", Content: "not json"}); err != nil || len(sender.sent) != 1 {
		t.Fatalf("group parse failure must stay silent: %v %#v", err, sender.sent)
	}
}
