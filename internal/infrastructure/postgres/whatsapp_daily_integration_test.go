//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lpyaia/llm-clinic-scheduler/internal/agent"
	"github.com/lpyaia/llm-clinic-scheduler/internal/domain"
)

func TestWhatsAppSchedulingUsesTheClinicDayOfTheMessage(t *testing.T) {
	const (
		from        = "5511999999999"
		firstText   = "Prefiro horários à tarde"
		selectText  = "Quero o horário das 14h"
		listText    = "Quais são meus atendimentos?"
		delayedText = "Quais horários estão disponíveis?"
	)

	f := setup(t)
	patient, err := f.service.StartSession(context.Background(), "Maria Silva", "+"+from)
	f.must(err)

	own := f.book(domain.Principal{PatientID: patient.Patient.ID}, f.slot(1, 9))
	available := f.slot(2, 14)
	f.slot(2, 9)

	var turns []string

	model := conversationModel(func(_ context.Context, in agent.Request) (agent.Response, error) {
		last := in.Messages[len(in.Messages)-1]
		if last.Role == "tool" {
			return agent.Response{Content: json.RawMessage(fmt.Sprintf(`{"appointment_ids":[%q]}`, own.ID))}, nil
		}

		turns = append(turns, last.Content)
		switch last.Content {
		case firstText:
			return conversationTool("find_available_slots", `{"doctor":"Ana","period":"afternoon"}`), nil
		case selectText:
			args := fmt.Sprintf(`{"slot_id":%q,"category":"consultation"}`, available)
			return conversationTool("create_appointment", args), nil
		case listText:
			if len(in.Messages) != 2 {
				t.Error("a new clinic day inherited message history")
			}

			return conversationTool("list_appointments", `{}`), nil
		default:
			return conversationTool("find_available_slots", `{"doctor":"Ana"}`), nil
		}
	})

	// Midnight in São Paulo falls at 03:00 UTC, while all messages here have the same UTC date.
	midnight := time.Date(2026, 10, 20, 3, 0, 0, 0, time.UTC)
	before := fmt.Sprint(midnight.Add(-time.Minute).Unix())
	after := fmt.Sprint(midnight.Unix())
	replies := make(chan whatsAppReply, 6)
	app := f.whatsAppWebhook(model, replies)
	postWhatsApp(t, app, from, "wamid.search", firstText, before)
	original := expectWhatsAppReply(t, replies, from, "wamid.search", "14:00")

	app = f.whatsAppWebhook(model, replies)
	postWhatsApp(t, app, from, "wamid.select", selectText, before)
	expectWhatsAppReply(t, replies, from, "wamid.select", "Para concluir esta operação")

	f.clock.now = midnight

	postWhatsApp(t, app, from, "wamid.appointments", listText, after)
	expectWhatsAppReply(t, replies, from, "wamid.appointments", "consulta com Dra. Ana Silva")

	for _, want := range []struct {
		date     string
		proposal bool
	}{
		{"2026-10-19", true},
		{"2026-10-20", false},
	} {
		id := uuid.NewSHA1(patient.Patient.ID, []byte("whatsapp:meta:123:"+want.date))
		locked, err := f.store.Acquire(context.Background(), patient.Patient.ID, id, agent.ConversationAccess{})
		f.must(err)

		state := locked.Snapshot()
		locked.Release()

		if (state.Proposal != nil) != want.proposal {
			t.Errorf("unexpected pending proposal for %s: %+v", want.date, state.Proposal)
		}
	}

	postWhatsApp(t, app, from, "wamid.today", delayedText, after)
	expectWhatsAppReply(t, replies, from, "wamid.today", "21/10/2026 às 09:00")

	postWhatsApp(t, app, from, "wamid.search", firstText, before)
	expectWhatsAppReply(t, replies, from, "wamid.search", original)

	postWhatsApp(t, app, from, "wamid.delayed", delayedText, before)

	delayed := expectWhatsAppReply(t, replies, from, "wamid.delayed", "14:00")
	if strings.Contains(delayed, "09:00") {
		t.Fatalf("late delivery lost the previous day's afternoon preference: %s", delayed)
	}

	if len(turns) != 5 {
		t.Fatalf("expected exactly five scheduling turns, got %v", turns)
	}
}

func TestWhatsAppReplaysAcceptedLegacyMessagesAndStartsFreshForNewOnes(t *testing.T) {
	const (
		from     = "5511999999999"
		oldID    = "wamid.legacy"
		oldText  = "Prefiro horários à tarde com a Dra. Ana"
		lateText = "Prefiro horários de manhã com a Dra. Ana"
		before   = "1792465140" // 2026-10-19 23:59:00 in São Paulo.
	)

	f := setup(t)
	ctx := context.Background()
	patient, err := f.service.StartSession(ctx, "Maria Silva", "+"+from)
	f.must(err)

	f.slot(2, 9)
	f.slot(2, 14)

	principal := domain.Principal{PatientID: patient.Patient.ID}
	legacy := uuid.NewSHA1(principal.PatientID, []byte("whatsapp:meta:123"))
	oldAgent, store := f.assistant(conversationModel(func(context.Context, agent.Request) (agent.Response, error) {
		return conversationTool("find_available_slots", `{"doctor":"Ana","period":"afternoon"}`), nil
	}))
	saved, err := oldAgent.ReplyMessage(ctx, principal, agent.MessageInput{
		ID: uuid.NewSHA1(legacy, []byte(oldID)), ConversationID: legacy,
		CreateConversation: true, Text: oldText,
	})
	f.must(err)
	f.must(store.Close())

	if !strings.Contains(saved.Message, "14:00") {
		t.Fatalf("legacy turn did not save its answer: %s", saved.Message)
	}

	var turns []string

	model := conversationModel(func(_ context.Context, in agent.Request) (agent.Response, error) {
		turns = append(turns, in.Messages[len(in.Messages)-1].Content)
		if len(in.Messages) != 2 {
			t.Error("a newly delivered message inherited legacy history")
		}

		return conversationTool("find_available_slots", `{"doctor":"Ana","period":"morning"}`), nil
	})

	replies := make(chan whatsAppReply, 3)
	app := f.whatsAppWebhook(model, replies)
	postWhatsApp(t, app, from, oldID, oldText, before)
	expectWhatsAppReply(t, replies, from, oldID, saved.Message)

	postWhatsApp(t, app, from, "wamid.new", lateText, before)
	expectWhatsAppReply(t, replies, from, "wamid.new", "09:00")
	postWhatsApp(t, app, from, oldID, oldText, before)
	expectWhatsAppReply(t, replies, from, oldID, saved.Message)

	if len(turns) != 1 || turns[0] != lateText {
		t.Fatalf("expected only the newly delivered message to start a turn, got %v", turns)
	}
}

func TestWhatsAppIgnoresSchedulingMessagesWithoutValidTimestamps(t *testing.T) {
	const from = "5511999999999"

	f := setup(t)
	_, err := f.service.StartSession(context.Background(), "Maria Silva", "+"+from)
	f.must(err)

	model := conversationModel(func(context.Context, agent.Request) (agent.Response, error) {
		t.Error("an invalid timestamp started a scheduling turn")
		return conversationTool("find_available_slots", `{}`), nil
	})

	timestamps := []any{nil, "", "yesterday", "-1", "1792465140.5", "999999999999999999999", 1792465140, true}

	replies := make(chan whatsAppReply, len(timestamps))
	app := f.whatsAppWebhook(model, replies)
	for i, timestamp := range timestamps {
		postWhatsApp(t, app, from, fmt.Sprintf("wamid.invalid.%d", i), "Quero agendar", timestamp)
	}

	if len(replies) != 0 {
		t.Errorf("sent %d replies to messages with invalid timestamps", len(replies))
	}
}
