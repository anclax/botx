package main

import (
	"bytes"
	"context"
	stdErrors "errors"
	"io"
	"strings"
	"testing"

	"github.com/anclax/botx/pkg/core/bot"
	"github.com/anclax/botx/pkg/core/session"
	clifront "github.com/anclax/botx/samples/cli/frontend"
	"github.com/anclax/botx/samples/common"
)

func TestCLISampleFlow(t *testing.T) {
	ctx := context.Background()
	sm, err := session.NewMemorySessionManager()
	if err != nil {
		t.Fatalf("session manager: %v", err)
	}

	input := strings.NewReader(strings.Join([]string{
		"/start",
		"1",
		"Buy milk",
		"/start",
		"route:/todo/1/toggle",
		"route:/todo/1/delete",
		"/start",
		"",
	}, "\n"))
	var output bytes.Buffer
	frontend := clifront.New(input, &output)
	cliBot, err := bot.NewCLIBot(sm, frontend)
	if err != nil {
		t.Fatalf("cli bot: %v", err)
	}

	store := common.NewTodoStore()
	stateProvider := common.NewTodoStateProvider(store)
	formValidator := &common.TodoFormValidator{}
	defaultHandler := &sampleHandler{cli: cliBot}
	commandHandler := &sampleCommandHandler{cli: cliBot}

	common.Register(cliBot, sm, stateProvider, formValidator, defaultHandler, commandHandler)

	for {
		update, err := frontend.ReadUpdate(ctx, bot.DefaultCLIChatID)
		if err != nil {
			if stdErrors.Is(err, io.EOF) {
				break
			}
			if stdErrors.Is(err, bot.ErrEmptyMessage) {
				continue
			}
			t.Fatalf("read update: %v", err)
		}
		if err := cliBot.HandleUpdate(ctx, update); err != nil {
			t.Fatalf("handle update: %v", err)
		}
	}

	log := output.String()
	if !strings.Contains(log, "No todos yet. Add one below. ✨") {
		t.Fatalf("expected empty list output, got: %s", log)
	}
	if !strings.Contains(log, "Todo added. Use the buttons to go back. ✅") {
		t.Fatalf("expected add success output, got: %s", log)
	}
	if !strings.Contains(log, "1. [ ] <code>Buy milk</code>") {
		t.Fatalf("expected todo list output, got: %s", log)
	}
	if !strings.Contains(log, "Todo marked done. ✅") {
		t.Fatalf("expected toggle output, got: %s", log)
	}
	if !strings.Contains(log, "Todo deleted. 🧹") {
		t.Fatalf("expected delete output, got: %s", log)
	}
}
