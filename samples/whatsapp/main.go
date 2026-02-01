package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/anclax/botx/pkg/core/bot"
	"github.com/anclax/botx/pkg/core/session"
	"github.com/anclax/botx/samples/common"
)

type sampleHandler struct{}

func (h *sampleHandler) HandleTextMessage(ctx context.Context, data string, chatID int64, b *bot.Bot) error {
	if strings.HasPrefix(data, "/") {
		return b.Route(ctx, chatID, data)
	}
	return b.SendMessage(ctx, chatID, &bot.Message{Text: "Type /start or select a button."})
}

func (h *sampleHandler) HandleCallbackData(ctx context.Context, _ string, chatID int64, b *bot.Bot) error {
	return b.SendMessage(ctx, chatID, &bot.Message{Text: "Unknown action."})
}

func (h *sampleHandler) HandleError(_ context.Context, _ error, _ int64, _ *bot.Bot) error {
	return nil
}

type sampleCommandHandler struct{}

func (h *sampleCommandHandler) HandleCommandStart(ctx context.Context, chatID int64, b *bot.Bot) error {
	return b.Route(ctx, chatID, "/")
}

func main() {
	token := strings.TrimSpace(os.Getenv("BOTX_WHATSAPP_TOKEN"))
	phoneNumberID := strings.TrimSpace(os.Getenv("BOTX_WHATSAPP_PHONE_NUMBER_ID"))
	verifyToken := strings.TrimSpace(os.Getenv("BOTX_WHATSAPP_VERIFY_TOKEN"))
	if token == "" || phoneNumberID == "" {
		fmt.Fprintln(os.Stderr, "BOTX_WHATSAPP_TOKEN and BOTX_WHATSAPP_PHONE_NUMBER_ID are required")
		os.Exit(1)
	}
	if verifyToken == "" {
		fmt.Fprintln(os.Stderr, "BOTX_WHATSAPP_VERIFY_TOKEN is required for webhook verification")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sm, err := session.NewMemorySessionManager()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	whatsAppBot, err := bot.NewWhatsAppBot(token, phoneNumberID, sm)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	store := common.NewTodoStore()
	stateProvider := common.NewTodoStateProvider(store)
	formValidator := &common.TodoFormValidator{}
	defaultHandler := &sampleHandler{}
	commandHandler := &sampleCommandHandler{}

	common.Register(whatsAppBot, sm, stateProvider, formValidator, defaultHandler, commandHandler)

	mux := http.NewServeMux()
	mux.HandleFunc("/webhook", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			mode := r.URL.Query().Get("hub.mode")
			token := r.URL.Query().Get("hub.verify_token")
			challenge := r.URL.Query().Get("hub.challenge")
			if mode == "subscribe" && token == verifyToken {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(challenge))
				return
			}
			w.WriteHeader(http.StatusForbidden)
		case http.MethodPost:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if err := whatsAppBot.HandleWebhook(r.Context(), body); err != nil {
				fmt.Fprintln(os.Stderr, err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}

	server := &http.Server{
		Addr:    ":" + port,
		Handler: mux,
	}

	go func() {
		<-ctx.Done()
		_ = server.Shutdown(context.Background())
	}()

	fmt.Printf("whatsapp bot listening on :%s\n", port)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
