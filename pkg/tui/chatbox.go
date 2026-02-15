package tui

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/pkg/errors"
)

const (
	DefaultChatID int64 = 1
	DefaultWidth        = 72
	DefaultPrompt       = "You> "
	DefaultTitle        = "BOT"
	minWidth            = 40
)

var ErrEmptyInput = errors.New("input is empty")

type Button struct {
	ID    string
	Label string
	Value string
}

type Message struct {
	Text       string
	ButtonGrid [][]Button
}

type Update struct {
	ChatID      int64
	Text        string
	ButtonValue string
}

type Option func(*Chatbox)

func WithWidth(width int) Option {
	return func(c *Chatbox) {
		c.width = width
	}
}

func WithPrompt(prompt string) Option {
	return func(c *Chatbox) {
		c.prompt = prompt
	}
}

func WithTitle(title string) Option {
	return func(c *Chatbox) {
		c.title = title
	}
}

func WithChatID(chatID int64) Option {
	return func(c *Chatbox) {
		c.chatID = chatID
	}
}

type Chatbox struct {
	reader      *bufio.Reader
	writer      *bufio.Writer
	width       int
	prompt      string
	title       string
	chatID      int64
	lastButtons []Button
}

func New(reader io.Reader, writer io.Writer, opts ...Option) *Chatbox {
	chatbox := &Chatbox{
		width:  envWidth(),
		prompt: DefaultPrompt,
		title:  DefaultTitle,
		chatID: DefaultChatID,
	}
	if reader != nil {
		chatbox.reader = bufio.NewReader(reader)
	}
	if writer != nil {
		chatbox.writer = bufio.NewWriter(writer)
	}
	for _, opt := range opts {
		opt(chatbox)
	}
	chatbox.width = sanitizeWidth(chatbox.width)
	return chatbox
}

func (c *Chatbox) SendMessage(ctx context.Context, message *Message) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if c.writer == nil {
		return errors.New("tui writer is not configured")
	}
	if message == nil {
		return errors.New("message is required")
	}

	lines, buttons := c.renderMessage(message)
	for _, line := range lines {
		if _, err := fmt.Fprintln(c.writer, line); err != nil {
			return errors.Wrap(err, "failed to write message")
		}
	}
	if _, err := fmt.Fprintln(c.writer); err != nil {
		return errors.Wrap(err, "failed to write message spacing")
	}
	if err := c.writer.Flush(); err != nil {
		return errors.Wrap(err, "failed to flush output")
	}

	if len(buttons) > 0 {
		c.lastButtons = buttons
	} else {
		c.lastButtons = nil
	}
	return nil
}

func (c *Chatbox) ReadUpdate(ctx context.Context) (*Update, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if c.reader == nil {
		return nil, errors.New("tui reader is not configured")
	}
	if c.writer == nil {
		return nil, errors.New("tui writer is not configured")
	}

	if _, err := fmt.Fprint(c.writer, c.prompt); err != nil {
		return nil, errors.Wrap(err, "failed to write prompt")
	}
	if err := c.writer.Flush(); err != nil {
		return nil, errors.Wrap(err, "failed to flush prompt")
	}

	line, err := c.reader.ReadString('\n')
	if err != nil {
		return nil, errors.Wrap(err, "failed to read input")
	}
	input := strings.TrimSpace(line)
	if input == "" {
		return nil, ErrEmptyInput
	}

	update := &Update{ChatID: c.chatID}
	if idx, err := strconv.Atoi(input); err == nil {
		if idx >= 1 && idx <= len(c.lastButtons) {
			update.ButtonValue = c.lastButtons[idx-1].Value
			return update, nil
		}
	}
	if value := c.resolveButton(input); value != "" {
		update.ButtonValue = value
		return update, nil
	}
	update.Text = input
	return update, nil
}

func (c *Chatbox) resolveButton(input string) string {
	for _, btn := range c.lastButtons {
		if input == btn.Value || input == btn.Label {
			return btn.Value
		}
	}
	return ""
}

func (c *Chatbox) renderMessage(message *Message) ([]string, []Button) {
	contentWidth := c.width
	content := make([]string, 0, 6)
	if c.title != "" {
		content = append(content, c.title, "")
	}
	if message.Text != "" {
		content = append(content, wrapText(message.Text, contentWidth)...)
	}
	buttonLines, buttons := formatButtons(message.ButtonGrid, contentWidth)
	if len(buttonLines) > 0 {
		if message.Text != "" {
			content = append(content, "")
		}
		content = append(content, buttonLines...)
	}
	if len(content) == 0 {
		content = append(content, "")
	}
	return renderBox(content, contentWidth), buttons
}

func formatButtons(grid [][]Button, width int) ([]string, []Button) {
	lines := make([]string, 0, len(grid))
	flat := make([]Button, 0)
	idx := 1
	for _, row := range grid {
		line := ""
		for _, btn := range row {
			label := btn.Label
			if label == "" {
				label = btn.Value
			}
			segmentPrefix := fmt.Sprintf("[%d] ", idx)
			segment := segmentPrefix + label
			flat = append(flat, btn)
			idx++

			if len(segment) > width {
				if line != "" {
					lines = append(lines, line)
					line = ""
				}
				wrapped := wrapText(label, width-len(segmentPrefix))
				for i, part := range wrapped {
					if i == 0 {
						lines = append(lines, segmentPrefix+part)
					} else {
						lines = append(lines, strings.Repeat(" ", len(segmentPrefix))+part)
					}
				}
				continue
			}

			if line == "" {
				line = segment
				continue
			}
			if len(line)+2+len(segment) <= width {
				line = line + "  " + segment
			} else {
				lines = append(lines, line)
				line = segment
			}
		}
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines, flat
}

func renderBox(content []string, width int) []string {
	border := "+" + strings.Repeat("-", width+2) + "+"
	lines := make([]string, 0, len(content)+2)
	lines = append(lines, border)
	for _, line := range content {
		lines = append(lines, "| "+padRight(line, width)+" |")
	}
	lines = append(lines, border)
	return lines
}

func padRight(line string, width int) string {
	if len(line) >= width {
		return line[:width]
	}
	return line + strings.Repeat(" ", width-len(line))
}

func wrapText(text string, width int) []string {
	if width <= 0 {
		return []string{text}
	}
	lines := make([]string, 0)
	for _, raw := range strings.Split(text, "\n") {
		if raw == "" {
			lines = append(lines, "")
			continue
		}
		words := strings.Fields(raw)
		if len(words) == 0 {
			lines = append(lines, "")
			continue
		}
		line := ""
		for _, word := range words {
			if len(word) > width {
				if line != "" {
					lines = append(lines, line)
					line = ""
				}
				for len(word) > width {
					lines = append(lines, word[:width])
					word = word[width:]
				}
				if word != "" {
					line = word
				}
				continue
			}
			if line == "" {
				line = word
				continue
			}
			if len(line)+1+len(word) <= width {
				line = line + " " + word
			} else {
				lines = append(lines, line)
				line = word
			}
		}
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func envWidth() int {
	width := DefaultWidth
	value := os.Getenv("COLUMNS")
	if value == "" {
		return width
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return width
	}
	if n-4 >= minWidth {
		width = n - 4
	}
	return width
}

func sanitizeWidth(width int) int {
	if width < minWidth {
		return minWidth
	}
	return width
}
