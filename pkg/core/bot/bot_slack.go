package bot

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anclax/botx/pkg/core/session"
	"github.com/pkg/errors"
)

const (
	SlackSessionKeyInputState = "__slack_input_state"

	slackSignatureVersion = "v0"
	slackTimestampSkew    = 5 * time.Minute
)

type SlackBot struct {
	token         string
	signingSecret string
	httpClient    *http.Client

	handler BotxHandler
	sm      session.SessionManager

	mu            sync.Mutex
	nextChatID    int64
	channelIDs    map[int64]string
	channelLookup map[string]int64
}

type SlackOption func(*SlackBot)

func WithSlackHTTPClient(client *http.Client) SlackOption {
	return func(b *SlackBot) {
		if client != nil {
			b.httpClient = client
		}
	}
}

func NewSlackBot(token string, signingSecret string, sm session.SessionManager, opts ...SlackOption) (*SlackBot, error) {
	if token == "" {
		return nil, errors.New("slack bot token is required")
	}
	if signingSecret == "" {
		return nil, errors.New("slack signing secret is required")
	}
	if sm == nil {
		return nil, errors.New("session manager is required")
	}
	bot := &SlackBot{
		token:         token,
		signingSecret: signingSecret,
		httpClient:    http.DefaultClient,
		sm:            sm,
		nextChatID:    1,
		channelIDs:    make(map[int64]string),
		channelLookup: make(map[string]int64),
	}
	for _, opt := range opts {
		opt(bot)
	}
	return bot, nil
}

func (b *SlackBot) RegisterBotxHandler(handler BotxHandler) {
	b.handler = handler
}

func (b *SlackBot) VerifySignature(body []byte, timestamp string, signature string) error {
	if timestamp == "" || signature == "" {
		return errors.New("missing slack signature headers")
	}
	parsed, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return errors.Wrap(err, "invalid slack timestamp")
	}
	requestTime := time.Unix(parsed, 0)
	if time.Since(requestTime) > slackTimestampSkew || time.Since(requestTime) < -slackTimestampSkew {
		return errors.New("slack request timestamp out of range")
	}
	base := fmt.Sprintf("%s:%s:%s", slackSignatureVersion, timestamp, string(body))
	mac := hmac.New(sha256.New, []byte(b.signingSecret))
	mac.Write([]byte(base))
	expected := slackSignatureVersion + "=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(signature)) {
		return errors.New("invalid slack signature")
	}
	return nil
}

func (b *SlackBot) HandleWebhook(ctx context.Context, body []byte, contentType string) (string, error) {
	if b.handler == nil {
		return "", errors.New("botx handler is not registered")
	}
	if len(body) == 0 {
		return "", errors.New("webhook payload is required")
	}
	if strings.HasPrefix(contentType, "application/x-www-form-urlencoded") {
		return b.handleInteractive(ctx, body)
	}
	return b.handleEvent(ctx, body)
}

func (b *SlackBot) SendMessage(ctx context.Context, chatID int64, message *Message) error {
	if message == nil {
		return errors.New("message is required")
	}
	channel, ok := b.channelForChatID(chatID)
	if !ok {
		return errors.New("slack channel is not available")
	}
	payload := slackPostMessage{
		Channel: channel,
		Text:    message.Text,
	}
	blocks := buildSlackBlocks(message)
	if len(blocks) > 0 {
		payload.Blocks = blocks
	}
	return b.sendAPI(ctx, payload)
}

func (b *SlackBot) SendCallbackData(ctx context.Context, chatID int64, data string) error {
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

func (b *SlackBot) SendForm(ctx context.Context, chatID int64, form *Form) error {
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
	if err := sess.Set(ctx, SlackSessionKeyInputState, form); err != nil {
		return errors.Wrap(err, "failed to set input state in session")
	}
	return nil
}

func (b *SlackBot) sendFormField(ctx context.Context, chatID int64, field *FormField) error {
	if field.Input == nil {
		return errors.Errorf("field has no type, should have `input`: %+v", field)
	}
	msg := &Message{Text: field.Input.Tip}
	if err := b.SendMessage(ctx, chatID, msg); err != nil {
		return errors.Wrap(err, "failed to send form field prompt")
	}
	return nil
}

func (b *SlackBot) handleEvent(ctx context.Context, body []byte) (string, error) {
	var envelope slackEventEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return "", errors.Wrap(err, "failed to parse slack event")
	}
	if envelope.Type == "url_verification" {
		return envelope.Challenge, nil
	}
	if envelope.Type != "event_callback" {
		return "", nil
	}
	if envelope.Event.Type != "message" {
		return "", nil
	}
	if envelope.Event.BotID != "" || envelope.Event.Subtype != "" {
		return "", nil
	}
	chatID := b.chatIDForChannel(envelope.Event.Channel)
	if err := b.handleMessage(ctx, chatID, envelope.Event.Text); err != nil {
		if handleErr := b.handler.HandleError(ctx, err, chatID, b); handleErr != nil {
			return "", handleErr
		}
	}
	return "", nil
}

func (b *SlackBot) handleInteractive(ctx context.Context, body []byte) (string, error) {
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return "", errors.Wrap(err, "failed to parse slack interactive payload")
	}
	payload := values.Get("payload")
	if payload == "" {
		return "", errors.New("missing slack interactive payload")
	}
	var interactive slackInteractivePayload
	if err := json.Unmarshal([]byte(payload), &interactive); err != nil {
		return "", errors.Wrap(err, "failed to decode slack interactive payload")
	}
	if interactive.Type != "block_actions" {
		return "", nil
	}
	chatID := b.chatIDForChannel(interactive.Channel.ID)
	callback := slackActionValue(interactive.Actions)
	if callback == "" {
		return "", errors.New("missing slack action value")
	}
	if err := b.SendCallbackData(ctx, chatID, callback); err != nil {
		if handleErr := b.handler.HandleError(ctx, err, chatID, b); handleErr != nil {
			return "", handleErr
		}
	}
	return "", nil
}

func (b *SlackBot) handleMessage(ctx context.Context, chatID int64, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.Wrap(ErrEmptyMessage, "slack message has no text")
	}
	sess, err := b.sm.Get(ctx, chatID)
	if err != nil {
		return errors.Wrap(err, "failed to get session")
	}
	val, err := sess.Get(ctx, SlackSessionKeyInputState)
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

func (b *SlackBot) handleInProgressForm(ctx context.Context, chatID int64, sess session.Session, text string, form *Form) (*ValidateResult, error) {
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
		if err := sess.Delete(ctx, SlackSessionKeyInputState); err != nil {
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
		if err := sess.Set(ctx, SlackSessionKeyInputState, form); err != nil {
			return nil, errors.Wrap(err, "failed to save input state to session")
		}
		if err := b.sendFormField(ctx, chatID, &form.Fields[form.Idx]); err != nil {
			return nil, errors.Wrap(err, "failed to send next form field")
		}
	}

	return &ValidateResult{Valid: true}, nil
}

func (b *SlackBot) sendAPI(ctx context.Context, payload slackPostMessage) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return errors.Wrap(err, "failed to marshal slack message")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://slack.com/api/chat.postMessage", bytes.NewReader(body))
	if err != nil {
		return errors.Wrap(err, "failed to create slack request")
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return errors.Wrap(err, "failed to send slack request")
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	var parsed slackResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return errors.Wrap(err, "failed to parse slack response")
	}
	if !parsed.OK {
		return errors.Errorf("slack request failed: %s", parsed.Error)
	}
	return nil
}

func (b *SlackBot) chatIDForChannel(channel string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if channel == "" {
		return 0
	}
	if id, ok := b.channelLookup[channel]; ok {
		return id
	}
	chatID := b.nextChatID
	b.nextChatID++
	b.channelLookup[channel] = chatID
	b.channelIDs[chatID] = channel
	return chatID
}

func (b *SlackBot) channelForChatID(chatID int64) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	channel, ok := b.channelIDs[chatID]
	return channel, ok
}

func slackActionValue(actions []slackAction) string {
	if len(actions) == 0 {
		return ""
	}
	if actions[0].Value != "" {
		return actions[0].Value
	}
	return actions[0].ActionID
}

func buildSlackBlocks(message *Message) []slackBlock {
	if message == nil {
		return nil
	}
	var blocks []slackBlock
	if message.Text != "" {
		blocks = append(blocks, slackBlock{
			Type: "section",
			Text: &slackText{
				Type: "mrkdwn",
				Text: message.Text,
			},
		})
	}
	if len(message.ButtonGrid) == 0 {
		return blocks
	}
	actionIndex := 0
	for _, row := range message.ButtonGrid {
		if len(row) == 0 {
			continue
		}
		chunk := make([]Button, 0, len(row))
		for _, btn := range row {
			chunk = append(chunk, btn)
			if len(chunk) == 5 {
				blocks = append(blocks, slackActionBlock(chunk, &actionIndex))
				chunk = chunk[:0]
			}
		}
		if len(chunk) > 0 {
			blocks = append(blocks, slackActionBlock(chunk, &actionIndex))
		}
	}
	return blocks
}

func slackActionBlock(buttons []Button, actionIndex *int) slackBlock {
	elements := make([]slackBlockElement, 0, len(buttons))
	for _, btn := range buttons {
		value := btn.CallbackData
		if value == "" {
			value = btn.Label
		}
		actionID := fmt.Sprintf("botx_action_%d", *actionIndex)
		*actionIndex = *actionIndex + 1
		elements = append(elements, slackBlockElement{
			Type:     "button",
			ActionID: actionID,
			Text: &slackText{
				Type: "plain_text",
				Text: btn.Label,
			},
			Value: value,
		})
	}
	return slackBlock{
		Type:     "actions",
		Elements: elements,
	}
}

type slackEventEnvelope struct {
	Type      string     `json:"type"`
	Challenge string     `json:"challenge"`
	Event     slackEvent `json:"event"`
}

type slackEvent struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Channel string `json:"channel"`
	BotID   string `json:"bot_id,omitempty"`
	Subtype string `json:"subtype,omitempty"`
}

type slackInteractivePayload struct {
	Type    string        `json:"type"`
	Actions []slackAction `json:"actions"`
	Channel slackChannel  `json:"channel"`
}

type slackAction struct {
	ActionID string `json:"action_id"`
	Value    string `json:"value"`
}

type slackChannel struct {
	ID string `json:"id"`
}

type slackPostMessage struct {
	Channel string       `json:"channel"`
	Text    string       `json:"text"`
	Blocks  []slackBlock `json:"blocks,omitempty"`
}

type slackBlock struct {
	Type     string              `json:"type"`
	Text     *slackText          `json:"text,omitempty"`
	Elements []slackBlockElement `json:"elements,omitempty"`
}

type slackText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type slackBlockElement struct {
	Type     string     `json:"type"`
	ActionID string     `json:"action_id,omitempty"`
	Text     *slackText `json:"text,omitempty"`
	Value    string     `json:"value,omitempty"`
}

type slackResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}
