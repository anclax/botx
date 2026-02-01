package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/anclax/botx/pkg/core/session"
	"github.com/pkg/errors"
)

const (
	WhatsAppSessionKeyInputState = "__wa_input_state"

	defaultWhatsAppAPIVersion = "v20.0"
	defaultWhatsAppBaseURL    = "https://graph.facebook.com"
)

type WhatsAppBot struct {
	token         string
	phoneNumberID string
	apiVersion    string
	baseURL       string
	httpClient    *http.Client

	handler BotxHandler
	sm      session.SessionManager
}

type WhatsAppOption func(*WhatsAppBot)

func WithWhatsAppHTTPClient(client *http.Client) WhatsAppOption {
	return func(b *WhatsAppBot) {
		if client != nil {
			b.httpClient = client
		}
	}
}

func WithWhatsAppAPIVersion(version string) WhatsAppOption {
	return func(b *WhatsAppBot) {
		if version != "" {
			b.apiVersion = strings.TrimPrefix(version, "/")
		}
	}
}

func WithWhatsAppBaseURL(baseURL string) WhatsAppOption {
	return func(b *WhatsAppBot) {
		if baseURL != "" {
			b.baseURL = strings.TrimRight(baseURL, "/")
		}
	}
}

func NewWhatsAppBot(token string, phoneNumberID string, sm session.SessionManager, opts ...WhatsAppOption) (*WhatsAppBot, error) {
	if token == "" {
		return nil, errors.New("whatsapp token is required")
	}
	if phoneNumberID == "" {
		return nil, errors.New("whatsapp phone number id is required")
	}
	if sm == nil {
		return nil, errors.New("session manager is required")
	}
	bot := &WhatsAppBot{
		token:         token,
		phoneNumberID: phoneNumberID,
		apiVersion:    defaultWhatsAppAPIVersion,
		baseURL:       defaultWhatsAppBaseURL,
		httpClient:    http.DefaultClient,
		sm:            sm,
	}
	for _, opt := range opts {
		opt(bot)
	}
	return bot, nil
}

func (b *WhatsAppBot) RegisterBotxHandler(handler BotxHandler) {
	b.handler = handler
}

func (b *WhatsAppBot) HandleWebhook(ctx context.Context, payload []byte) error {
	if b.handler == nil {
		return errors.New("botx handler is not registered")
	}
	if len(payload) == 0 {
		return errors.New("webhook payload is required")
	}
	var webhook whatsAppWebhook
	if err := json.Unmarshal(payload, &webhook); err != nil {
		return errors.Wrap(err, "failed to parse webhook payload")
	}
	for _, entry := range webhook.Entry {
		for _, change := range entry.Changes {
			for _, message := range change.Value.Messages {
				if err := b.handleMessage(ctx, message); err != nil {
					chatID, parseErr := parseWhatsAppChatID(message.From)
					if parseErr != nil {
						chatID = 0
					}
					if handleErr := b.handler.HandleError(ctx, err, chatID, b); handleErr != nil {
						return handleErr
					}
				}
			}
		}
	}
	return nil
}

func (b *WhatsAppBot) SendMessage(ctx context.Context, chatID int64, message *Message) error {
	if message == nil {
		return errors.New("message is required")
	}
	payload := &whatsAppSendMessage{
		MessagingProduct: "whatsapp",
		To:               strconv.FormatInt(chatID, 10),
	}

	buttons := flattenButtons(message.ButtonGrid)
	if len(buttons) > 0 {
		payload.Type = "interactive"
		payload.Interactive = &whatsAppInteractive{
			Type: "button",
			Body: whatsAppBody{Text: message.Text},
			Action: whatsAppAction{
				Buttons: toWhatsAppButtons(buttons),
			},
		}
	} else {
		payload.Type = "text"
		payload.Text = &whatsAppText{Body: message.Text}
	}

	return b.sendAPI(ctx, payload)
}

func (b *WhatsAppBot) SendCallbackData(ctx context.Context, chatID int64, data string) error {
	if b.handler == nil {
		return errors.New("botx handler is not registered")
	}
	if data == "" {
		return errors.New("callback data is required")
	}
	if err := b.handler.HandleCallbackData(ctx, data, chatID, b); err != nil {
		return errors.Wrap(err, "failed to handle callback data")
	}
	return nil
}

func (b *WhatsAppBot) SendForm(ctx context.Context, chatID int64, form *Form) error {
	if len(form.Fields) == 0 {
		return errors.New("form has no fields")
	}
	if err := b.sendFormField(ctx, chatID, &form.Fields[0]); err != nil {
		return errors.Wrap(err, "failed to send first form field")
	}
	sess, err := b.sm.Get(ctx, chatID)
	if err != nil {
		return errors.Wrap(err, "failed to get session")
	}
	if err := sess.Set(ctx, WhatsAppSessionKeyInputState, form); err != nil {
		return errors.Wrap(err, "failed to set input state in session")
	}
	return nil
}

func (b *WhatsAppBot) sendFormField(ctx context.Context, chatID int64, field *FormField) error {
	if field.Input == nil {
		return errors.Errorf("field has no type, should have `input`: %+v", field)
	}
	msg := &Message{Text: field.Input.Tip}
	if err := b.SendMessage(ctx, chatID, msg); err != nil {
		return errors.Wrap(err, "failed to send form field prompt")
	}
	return nil
}

func (b *WhatsAppBot) handleMessage(ctx context.Context, message whatsAppIncomingMessage) error {
	chatID, err := parseWhatsAppChatID(message.From)
	if err != nil {
		return errors.Wrap(err, "invalid whatsapp sender id")
	}
	sess, err := b.sm.Get(ctx, chatID)
	if err != nil {
		return errors.Wrap(err, "failed to get session")
	}

	if callbackData := extractWhatsAppCallback(message); callbackData != "" {
		return b.SendCallbackData(ctx, chatID, callbackData)
	}

	text := message.TextValue()
	if text == "" {
		return errors.Wrap(ErrEmptyMessage, "whatsapp message has no text or callback data")
	}

	val, err := sess.Get(ctx, WhatsAppSessionKeyInputState)
	if err == nil {
		form, ok := val.(*Form)
		if !ok {
			return errors.Errorf("invalid input state type: %T", val)
		}
		for {
			validation, err := b.handleInProgressForm(ctx, chatID, sess, text, form)
			if err != nil {
				return errors.Wrap(err, "failed to handle form input")
			}
			if validation.Valid {
				break
			}
			if err := b.SendMessage(ctx, chatID, &Message{Text: validation.ErrorMessage}); err != nil {
				return errors.Wrap(err, "failed to send validation error message")
			}
		}
		return nil
	}
	if !errors.Is(err, session.ErrKeyNotFound) {
		return errors.Wrap(err, "failed to get input state from session")
	}

	if err := b.handler.HandleTextMessage(ctx, text, chatID, b); err != nil {
		return errors.Wrap(err, "failed to handle text message")
	}
	return nil
}

func (b *WhatsAppBot) handleInProgressForm(ctx context.Context, chatID int64, sess session.Session, text string, form *Form) (*ValidateResult, error) {
	field := form.Fields[form.Idx]
	if field.Validator != nil {
		result, err := b.handler.Validate(ctx, chatID, form.URL, *field.Validator, text)
		if err != nil {
			return nil, errors.Wrap(err, "failed to validate form input")
		}
		if !result.Valid {
			return result, nil
		}
	}
	if field.Input != nil {
		field.Input.Value = text
	}
	form.Fields[form.Idx] = field
	form.Idx++
	if form.Idx == len(form.Fields) {
		if err := sess.Delete(ctx, WhatsAppSessionKeyInputState); err != nil {
			return nil, errors.Wrap(err, "failed to clear input state from session")
		}
		raw, err := marshalFormValues(form)
		if err != nil {
			return nil, errors.Wrap(err, "failed to marshal form values to json")
		}
		query := form.URL.Query()
		query.Add("values", string(raw))
		form.URL.RawQuery = query.Encode()
		if err := b.SendCallbackData(ctx, chatID, SubmitForm(form.URL.String())); err != nil {
			return nil, errors.Wrap(err, "failed to submit form data")
		}
	} else {
		if err := sess.Set(ctx, WhatsAppSessionKeyInputState, form); err != nil {
			return nil, errors.Wrap(err, "failed to save input state to session")
		}
		if err := b.sendFormField(ctx, chatID, &form.Fields[form.Idx]); err != nil {
			return nil, errors.Wrap(err, "failed to send next form field")
		}
	}

	return &ValidateResult{Valid: true}, nil
}

func (b *WhatsAppBot) sendAPI(ctx context.Context, payload *whatsAppSendMessage) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return errors.Wrap(err, "failed to marshal whatsapp message")
	}
	url := b.messagesURL()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return errors.Wrap(err, "failed to create whatsapp request")
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return errors.Wrap(err, "failed to send whatsapp request")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return errors.Errorf("whatsapp request failed: %s", strings.TrimSpace(string(respBody)))
	}
	return nil
}

func (b *WhatsAppBot) messagesURL() string {
	base := strings.TrimRight(b.baseURL, "/")
	version := strings.TrimPrefix(b.apiVersion, "/")
	return fmt.Sprintf("%s/%s/%s/messages", base, version, b.phoneNumberID)
}

func parseWhatsAppChatID(value string) (int64, error) {
	chatID, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, err
	}
	return chatID, nil
}

func extractWhatsAppCallback(message whatsAppIncomingMessage) string {
	if message.Button != nil {
		if message.Button.Payload != "" {
			return message.Button.Payload
		}
		return message.Button.Text
	}
	if message.Interactive != nil && message.Interactive.ButtonReply != nil {
		if message.Interactive.ButtonReply.ID != "" {
			return message.Interactive.ButtonReply.ID
		}
		return message.Interactive.ButtonReply.Title
	}
	return ""
}

func flattenButtons(grid [][]Button) []Button {
	var buttons []Button
	for _, row := range grid {
		for _, btn := range row {
			buttons = append(buttons, btn)
		}
	}
	return buttons
}

func toWhatsAppButtons(buttons []Button) []whatsAppButton {
	if len(buttons) > 3 {
		buttons = buttons[:3]
	}
	result := make([]whatsAppButton, 0, len(buttons))
	for _, btn := range buttons {
		id := btn.CallbackData
		if id == "" {
			id = btn.Label
		}
		result = append(result, whatsAppButton{
			Type: "reply",
			Reply: whatsAppReply{
				ID:    id,
				Title: btn.Label,
			},
		})
	}
	return result
}

type whatsAppWebhook struct {
	Entry []whatsAppEntry `json:"entry"`
}

type whatsAppEntry struct {
	Changes []whatsAppChange `json:"changes"`
}

type whatsAppChange struct {
	Value whatsAppChangeValue `json:"value"`
}

type whatsAppChangeValue struct {
	Messages []whatsAppIncomingMessage `json:"messages"`
}

type whatsAppIncomingMessage struct {
	From        string                  `json:"from"`
	Type        string                  `json:"type"`
	Text        *whatsAppText           `json:"text,omitempty"`
	Button      *whatsAppIncomingButton `json:"button,omitempty"`
	Interactive *whatsAppInteractiveIn  `json:"interactive,omitempty"`
}

func (m whatsAppIncomingMessage) TextValue() string {
	if m.Text == nil {
		return ""
	}
	return m.Text.Body
}

type whatsAppIncomingButton struct {
	Payload string `json:"payload"`
	Text    string `json:"text"`
}

type whatsAppInteractiveIn struct {
	Type        string               `json:"type"`
	ButtonReply *whatsAppButtonReply `json:"button_reply,omitempty"`
}

type whatsAppButtonReply struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type whatsAppSendMessage struct {
	MessagingProduct string               `json:"messaging_product"`
	To               string               `json:"to"`
	Type             string               `json:"type"`
	Text             *whatsAppText        `json:"text,omitempty"`
	Interactive      *whatsAppInteractive `json:"interactive,omitempty"`
}

type whatsAppText struct {
	Body string `json:"body"`
}

type whatsAppInteractive struct {
	Type   string         `json:"type"`
	Body   whatsAppBody   `json:"body"`
	Action whatsAppAction `json:"action"`
}

type whatsAppBody struct {
	Text string `json:"text"`
}

type whatsAppAction struct {
	Buttons []whatsAppButton `json:"buttons"`
}

type whatsAppButton struct {
	Type  string        `json:"type"`
	Reply whatsAppReply `json:"reply"`
}

type whatsAppReply struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}
