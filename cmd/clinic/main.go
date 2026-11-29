package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/lpyaia/llm-clinic-scheduler/internal/adapters/httpapi"
	"github.com/lpyaia/llm-clinic-scheduler/internal/adapters/openai"
	"github.com/lpyaia/llm-clinic-scheduler/internal/agent"
	"github.com/lpyaia/llm-clinic-scheduler/internal/application"
	"github.com/lpyaia/llm-clinic-scheduler/internal/config"
	"github.com/lpyaia/llm-clinic-scheduler/internal/infrastructure/postgres"
	"github.com/lpyaia/llm-clinic-scheduler/internal/knowledge"
	"github.com/lpyaia/llm-clinic-scheduler/internal/timeouts"
	"github.com/lpyaia/llm-clinic-scheduler/internal/trace"
)

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}

	return fallback
}
func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("command_failed", "error", err.Error())
		os.Exit(1)
	}
}
func run(logger *slog.Logger) error {
	command := "serve"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}

	if command != "serve" && command != "migrate" && command != "seed" && command != "complete-due" {
		return fmt.Errorf("use: clinic [serve|migrate|seed|complete-due]")
	}

	if err := config.LoadEnv(); err != nil {
		return err
	}

	timeoutConfig, err := timeouts.Load()
	if err != nil {
		return err
	}

	loc, err := time.LoadLocation(env("CLINIC_TIMEZONE", "America/Sao_Paulo"))
	if err != nil {
		return err
	}

	store, err := postgres.Open(env("DATABASE_URL", "postgres://clinic:clinic@localhost:5432/clinic?sslmode=disable"))
	if err != nil {
		return errors.New("não foi possível conectar ao PostgreSQL; verifique DATABASE_URL e o serviço do banco")
	}
	defer func() {
		if err := store.Close(); err != nil {
			logger.Error("database_close_failed", "error", err.Error())
		}
	}()

	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if command != "serve" {
		ctx, cancel := timeouts.Context(signalCtx, timeoutConfig.Command)
		defer cancel()

		switch command {
		case "migrate":
			return store.Migrate(ctx)
		case "seed":
			return store.Seed(ctx, time.Now(), loc)
		case "complete-due":
			count, err := store.CompleteDue(ctx, time.Now())
			if err == nil {
				logger.Info("appointments_completed", "count", count)
			}

			return err
		}
	}

	service := &application.Service{Repo: store, Clock: application.SystemClock{}, Location: loc}

	var assistant *agent.Agent

	if key := os.Getenv("OPENAI_API_KEY"); key != "" {
		model := &openai.Client{APIKey: key, Model: env("OPENAI_MODEL", "gpt-4.1-mini")}
		assistant = agent.NewWithConversations(service, model, store)
		assistant.ClinicContact = os.Getenv("CLINIC_CONTACT")

		dimensions, err := strconv.Atoi(env("EMBEDDING_DIMENSIONS", "1536"))
		if err != nil {
			return knowledge.ErrConfiguration
		}

		assistant.Knowledge, err = knowledge.New(store, &openai.Embeddings{APIKey: key}, knowledge.EmbeddingConfig{
			Provider: "openai", Model: env("EMBEDDING_MODEL", "text-embedding-3-small"), Dimensions: dimensions,
		})
		if err != nil {
			return err
		}

		if path := os.Getenv("CLINIC_TRACE_FILE"); path != "" {
			var pricing *trace.Pricing

			if pricePath := os.Getenv("CLINIC_MODEL_PRICES_FILE"); pricePath != "" {
				priceFile, err := os.Open(pricePath)
				if err != nil {
					return errors.New("não foi possível abrir CLINIC_MODEL_PRICES_FILE")
				}

				pricing, err = trace.LoadPricing(priceFile)
				closeErr := priceFile.Close()
				if err != nil || closeErr != nil {
					return errors.New("CLINIC_MODEL_PRICES_FILE inválido; verifique moeda, modelos e preços")
				}
			}

			file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return errors.New("não foi possível abrir CLINIC_TRACE_FILE; verifique o diretório e as permissões")
			}
			defer func() {
				if err := file.Close(); err != nil {
					logger.Error("trace_close_failed")
				}

				if assistant.Traces.Failures() > 0 {
					logger.Warn("trace_export_failed", "count", assistant.Traces.Failures())
				}
			}()

			assistant.Traces = trace.NewJSONL(file, trace.Options{
				Pricing:                 pricing,
				CaptureSyntheticContent: os.Getenv("CLINIC_TRACE_SYNTHETIC") == "true",
				Secrets: []string{
					key, os.Getenv("DATABASE_URL"), os.Getenv("TEST_DATABASE_URL"),
					os.Getenv("WHATSAPP_META_VERIFY_TOKEN"), os.Getenv("WHATSAPP_META_APP_SECRET"),
					os.Getenv("WHATSAPP_META_ACCESS_TOKEN"),
				},
			})
		}
	}

	app := httpapi.New(service, store.Ping, logger, timeoutConfig.HTTPRequest, assistant)
	if err := registerWhatsApp(app, store, assistant, loc); err != nil {
		return err
	}

	stopped := make(chan struct{})

	go func() {
		select {
		case <-signalCtx.Done():
			_ = app.ShutdownWithTimeout(10 * time.Second)
		case <-stopped:
		}
	}()

	err = app.Listen(env("HTTP_ADDR", "127.0.0.1:3000"))

	close(stopped)

	return err
}
