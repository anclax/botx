package tui

import (
	"context"
	"encoding/json"

	"github.com/anclax/botx/pkg/core/bot"
	"github.com/anclax/botx/pkg/core/session"
	"github.com/pkg/errors"
)

const (
	SessionKeyInputState = "__tui_input_state"
)

type Connector struct {
	chatbox *Chatbox
	handler bot.BotxHandler
	sm      session.SessionManager
}

func NewConnector(sm session.SessionManager, chatbox *Chatbox) (*Connector, error) {
	if sm == nil {
		return nil, errors.New("session manager is required")
	}
	if chatbox == nil {
		return nil, errors.New("chatbox is required")
	}
	return &Connector{
		chatbox: chatbox,
		sm:      sm,
	}, nil
}

func (c *Connector) RegisterBotxHandler(handler bot.BotxHandler) {
	c.handler = handler
}

func (c *Connector) SendMessage(ctx context.Context, chatID int64, message *bot.Message) error {
	if c.chatbox == nil {
		return errors.New("tui chatbox is not configured")
	}
	if chatID != 0 {
		c.chatbox.chatID = chatID
	}
	return c.chatbox.SendMessage(ctx, toTUIMessage(message))
}

func (c *Connector) SendForm(ctx context.Context, chatID int64, form *bot.Form) error {
	if len(form.Fields) == 0 {
		return errors.New("form has no fields")
	}
	if err := c.sendFormField(ctx, chatID, &form.Fields[0]); err != nil {
		return errors.Wrap(err, "failed to send first form field")
	}
	sess, err := c.sm.Get(ctx, chatID)
	if err != nil {
		return errors.Wrap(err, "failed to get session")
	}
	if err := sess.Set(ctx, SessionKeyInputState, form); err != nil {
		return errors.Wrap(err, "failed to set input state in session")
	}
	return nil
}

func (c *Connector) SendCallbackData(ctx context.Context, chatID int64, data string) error {
	if c.handler == nil {
		return errors.New("botx handler is not registered")
	}
	if data == "" {
		return errors.New("callback data is required")
	}
	if err := c.handler.HandleCallbackData(ctx, data, chatID, c); err != nil {
		return errors.Wrap(err, "failed to handle callback data")
	}
	return nil
}

func (c *Connector) HandleUpdate(ctx context.Context, update *Update) error {
	if update == nil {
		return errors.New("tui update is required")
	}
	chatID := update.ChatID
	if chatID == 0 {
		chatID = DefaultChatID
	}
	if err := c.handleUpdate(ctx, chatID, update); err != nil {
		if c.handler == nil {
			return err
		}
		if handleErr := c.handler.HandleError(ctx, err, chatID, c); handleErr != nil {
			return handleErr
		}
	}
	return nil
}

func (c *Connector) handleUpdate(ctx context.Context, chatID int64, update *Update) error {
	if c.handler == nil {
		return errors.New("botx handler is not registered")
	}
	sess, err := c.sm.Get(ctx, chatID)
	if err != nil {
		return errors.Wrap(err, "failed to get session")
	}

	if update.ButtonValue != "" {
		return c.SendCallbackData(ctx, chatID, update.ButtonValue)
	}

	if update.Text == "" {
		return errors.Wrap(bot.ErrEmptyMessage, "tui update has no text or callback data")
	}

	val, err := sess.Get(ctx, SessionKeyInputState)
	if err == nil {
		form, ok := val.(*bot.Form)
		if !ok {
			return errors.Errorf("invalid input state type: %T", val)
		}
		for {
			validation, err := c.handleInProgressForm(ctx, chatID, sess, update.Text, form)
			if err != nil {
				return errors.Wrap(err, "failed to handle form input")
			}
			if validation.Valid {
				break
			}
			if err := c.SendMessage(ctx, chatID, &bot.Message{
				Text:       validation.ErrorMessage,
				ParseMode:  "HTML",
				ButtonGrid: [][]bot.Button{},
			}); err != nil {
				return errors.Wrap(err, "failed to send validation error message")
			}
		}
		return nil
	}
	if !errors.Is(err, session.ErrKeyNotFound) {
		return errors.Wrap(err, "failed to get input state from session")
	}

	if err := c.handler.HandleTextMessage(ctx, update.Text, chatID, c); err != nil {
		return errors.Wrap(err, "failed to handle text message")
	}
	return nil
}

func (c *Connector) sendFormField(ctx context.Context, chatID int64, field *bot.FormField) error {
	if field.Input == nil {
		return errors.Errorf("field has no type, should have `input`: %+v", field)
	}
	msg := &bot.Message{
		Text:      field.Input.Tip,
		ParseMode: "HTML",
	}
	if err := c.SendMessage(ctx, chatID, msg); err != nil {
		return errors.Wrap(err, "failed to send form field prompt")
	}
	return nil
}

func (c *Connector) handleInProgressForm(ctx context.Context, chatID int64, sess session.Session, text string, form *bot.Form) (*bot.ValidateResult, error) {
	field := form.Fields[form.Idx]
	if field.Validator != nil {
		result, err := c.handler.Validate(ctx, chatID, form.URL, *field.Validator, text)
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
		if err := sess.Delete(ctx, SessionKeyInputState); err != nil {
			return nil, errors.Wrap(err, "failed to clear input state from session")
		}
		raw, err := marshalFormValues(form)
		if err != nil {
			return nil, errors.Wrap(err, "failed to marshal form values to json")
		}
		query := form.URL.Query()
		query.Add("values", string(raw))
		form.URL.RawQuery = query.Encode()
		if err := c.SendCallbackData(ctx, chatID, bot.SubmitForm(form.URL.String())); err != nil {
			return nil, errors.Wrap(err, "failed to submit form data")
		}
	} else {
		if err := sess.Set(ctx, SessionKeyInputState, form); err != nil {
			return nil, errors.Wrap(err, "failed to save input state to session")
		}
		if err := c.sendFormField(ctx, chatID, &form.Fields[form.Idx]); err != nil {
			return nil, errors.Wrap(err, "failed to send next form field")
		}
	}

	return &bot.ValidateResult{Valid: true}, nil
}

func marshalFormValues(form *bot.Form) ([]byte, error) {
	m := make(bot.FormValues)
	for _, field := range form.Fields {
		if field.Input != nil {
			m[field.ID] = field.Input.Value
		}
	}
	return json.Marshal(m)
}

func toTUIMessage(message *bot.Message) *Message {
	if message == nil {
		return &Message{}
	}
	converted := &Message{
		Text: message.Text,
	}
	if len(message.ButtonGrid) == 0 {
		return converted
	}
	converted.ButtonGrid = make([][]Button, 0, len(message.ButtonGrid))
	for _, row := range message.ButtonGrid {
		if len(row) == 0 {
			converted.ButtonGrid = append(converted.ButtonGrid, nil)
			continue
		}
		newRow := make([]Button, 0, len(row))
		for _, btn := range row {
			newRow = append(newRow, Button{
				ID:    btn.ID,
				Label: btn.Label,
				Value: btn.CallbackData,
			})
		}
		converted.ButtonGrid = append(converted.ButtonGrid, newRow)
	}
	return converted
}
