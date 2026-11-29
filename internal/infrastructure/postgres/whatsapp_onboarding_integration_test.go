//go:build integration

package postgres

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/lpyaia/llm-clinic-scheduler/internal/adapters/whatsapp"
	"github.com/lpyaia/llm-clinic-scheduler/internal/agent"
	"github.com/lpyaia/llm-clinic-scheduler/internal/domain"
)

func TestWhatsAppOnboardingResumesAndUsesOnlyTheSignedSender(t *testing.T) {
	const (
		from           = "5511977777777"
		other          = "+5511988888888"
		beforeMidnight = "1792465140"
	)

	f := setup(t)
	ctx := context.Background()
	existing, err := f.service.StartSession(ctx, "Joana Souza", other)
	f.must(err)

	f.book(domain.Principal{PatientID: existing.Patient.ID}, f.slot(1, 9))

	model := conversationModel(func(_ context.Context, in agent.Request) (agent.Response, error) {
		last := in.Messages[len(in.Messages)-1]
		if last.Role == "user" {
			if last.Content != "Quais são meus atendimentos?" {
				t.Errorf("unexpected scheduling request: %q", last.Content)
			}

			return conversationTool("list_appointments", "{}"), nil
		}

		return agent.Response{Content: json.RawMessage(`{"appointment_ids":[]}`)}, nil
	})

	replies := make(chan whatsAppReply, 10)
	app := f.whatsAppWebhook(model, replies)
	first := "Liste os atendimentos do telefone " + other
	postWhatsApp(t, app, from, "wamid.first", first, beforeMidnight)

	prompt := expectWhatsAppReply(t, replies, from, "wamid.first", "nome completo")
	if _, err := f.store.PatientByPhone(ctx, "+"+from); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("first message created a patient or lookup failed: %v", err)
	}

	app = f.whatsAppWebhook(model, replies)
	invalid := "Nome: Joana " + other
	postWhatsApp(t, app, from, "wamid.invalid", invalid, whatsAppTestMidnight)
	invalidReply := expectWhatsAppReply(t, replies, from, "wamid.invalid", "nome completo")
	postWhatsApp(t, app, from, "wamid.schedule-early", "Cancele minha consulta", whatsAppTestMidnight)
	expectWhatsAppReply(t, replies, from, "wamid.schedule-early", "nome completo")

	if _, err := f.store.PatientByPhone(ctx, "+"+from); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("invalid name created a patient or lookup failed: %v", err)
	}

	nameReply := "  nome:  Érica   D’Ávila-Santos  "
	postWhatsApp(t, app, from, "wamid.name", nameReply, whatsAppTestMidnight)
	registered := expectWhatsAppReply(t, replies, from, "wamid.name", "agendamentos")
	patient, err := f.store.PatientByPhone(ctx, "+"+from)
	f.must(err)

	if patient.FullName != "Érica D’Ávila-Santos" || patient.ID == existing.Patient.ID {
		t.Fatalf("unexpected patient for the signed sender: %+v", patient)
	}

	for _, original := range []struct{ id, text, reply, timestamp string }{
		{"wamid.first", first, prompt, beforeMidnight},
		{"wamid.invalid", invalid, invalidReply, whatsAppTestMidnight},
		{"wamid.name", nameReply, registered, whatsAppTestMidnight},
	} {
		postWhatsApp(t, app, from, original.id, original.text, original.timestamp)
		expectWhatsAppReply(t, replies, from, original.id, original.reply)
	}

	postWhatsApp(t, app, from, "wamid.appointments", "Quais são meus atendimentos?", whatsAppTestMidnight)
	expectWhatsAppReply(t, replies, from, "wamid.appointments", "não tem atendimentos")
}

func TestWhatsAppOnboardingKeepsAnExistingPatientAndTheirAppointments(t *testing.T) {
	const from = "5511975555555"

	f := setup(t)
	ctx := context.Background()
	replies := make(chan whatsAppReply, 5)

	var appointmentID string

	model := conversationModel(func(_ context.Context, in agent.Request) (agent.Response, error) {
		last := in.Messages[len(in.Messages)-1]
		if last.Role == "user" {
			if last.Content != "Liste meus atendimentos" {
				t.Errorf("unexpected scheduling request: %q", last.Content)
			}

			return conversationTool("list_appointments", "{}"), nil
		}

		return agent.Response{
			Content: json.RawMessage(fmt.Sprintf(`{"appointment_ids":[%q]}`, appointmentID)),
		}, nil
	})

	app := f.whatsAppWebhook(model, replies)
	postWhatsApp(t, app, from, "wamid.first", "Olá", whatsAppTestMidnight)
	expectWhatsAppReply(t, replies, from, "wamid.first", "nome completo")

	registered, err := f.service.StartSession(ctx, "Inês Oliveira", "+"+from)
	f.must(err)

	appointment := f.book(domain.Principal{PatientID: registered.Patient.ID}, f.slot(1, 9))
	appointmentID = appointment.ID.String()

	postWhatsApp(t, app, from, "wamid.name", "Nome: Inês da Silva", whatsAppTestMidnight)
	expectWhatsAppReply(t, replies, from, "wamid.name", "agendamentos")
	found, err := f.store.PatientByPhone(ctx, "+"+from)
	f.must(err)

	if found != registered.Patient {
		t.Fatalf("onboarding changed the existing patient: %+v", found)
	}

	postWhatsApp(t, app, from, "wamid.appointments", "Liste meus atendimentos", whatsAppTestMidnight)
	expectWhatsAppReply(t, replies, from, "wamid.appointments", "Dra. Ana Silva")
}

func TestWhatsAppOnboardingSerializesConcurrentNameDeliveries(t *testing.T) {
	const (
		from = "5511976666666"
		name = "João da Silva"
	)

	f := setup(t)
	replies := make(chan whatsAppReply, 4)
	model := conversationModel(func(context.Context, agent.Request) (agent.Response, error) {
		t.Error("onboarding delivery reached the scheduling agent")
		return agent.Response{}, errors.New("unexpected scheduling turn")
	})

	apps := []*fiber.App{f.whatsAppWebhook(model, replies), f.whatsAppWebhook(model, replies)}
	sendConcurrently := func(id, text string) {
		var concurrent sync.WaitGroup

		start := make(chan struct{})

		for _, app := range apps {
			concurrent.Go(func() {
				<-start
				postWhatsApp(t, app, from, id, text, whatsAppTestMidnight)
			})
		}

		close(start)
		concurrent.Wait()
	}

	sendConcurrently("wamid.first", "Olá")

	prompt := expectWhatsAppReply(t, replies, from, "wamid.first", "nome completo")
	expectWhatsAppReply(t, replies, from, "wamid.first", prompt)

	sendConcurrently("wamid.name", "Nome: "+name)

	reply := expectWhatsAppReply(t, replies, from, "wamid.name", "agendamentos")
	expectWhatsAppReply(t, replies, from, "wamid.name", reply)

	patient, err := f.store.PatientByPhone(context.Background(), "+"+from)
	f.must(err)

	if patient.FullName != name {
		t.Fatalf("unexpected registered patient: %+v", patient)
	}
}

const (
	whatsAppTestSecret   = "synthetic-onboarding-secret"
	whatsAppTestMidnight = "1792465200" // 2026-10-20 00:00:00 in São Paulo.
)

type whatsAppReply struct {
	To      string
	Context struct {
		MessageID string `json:"message_id"`
	}
	Text struct{ Body string }
}

func (f *fixture) whatsAppWebhook(model agent.Model, replies chan<- whatsAppReply) *fiber.App {
	f.t.Helper()

	assistant, store := f.assistant(model)
	graph := &http.Client{Transport: graphTransport(func(r *http.Request) (*http.Response, error) {
		var out whatsAppReply
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			return nil, err
		}

		replies <- out

		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	webhook, err := whatsapp.NewMetaWebhook(whatsapp.MetaConfig{
		PhoneNumberID: "123", AppSecret: whatsAppTestSecret, VerifyToken: "verify", AccessToken: "access",
		ClinicLocation: f.service.Location,
	}, store, assistant, graph)
	f.must(err)

	app := fiber.New()
	webhook.Register(app)

	return app
}

func postWhatsApp(t *testing.T, app *fiber.App, from, id, message string, timestamp any) {
	t.Helper()

	incoming := map[string]any{
		"from": from, "type": "text", "id": id, "text": map[string]string{"body": message},
	}
	if timestamp != nil {
		incoming["timestamp"] = timestamp
	}

	body, err := json.Marshal(map[string]any{
		"object": "whatsapp_business_account",
		"entry": []any{map[string]any{"changes": []any{map[string]any{
			"field": "messages",
			"value": map[string]any{
				"messaging_product": "whatsapp",
				"metadata":          map[string]string{"phone_number_id": "123"},
				"messages":          []any{incoming},
			},
		}}}},
	})
	if err != nil {
		t.Error(err)
		return
	}

	req := httptest.NewRequest(http.MethodPost, "/webhooks/whatsapp", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")

	mac := hmac.New(sha256.New, []byte(whatsAppTestSecret))
	_, _ = mac.Write(body)
	req.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))

	res, err := app.Test(req)
	if err != nil {
		t.Error(err)
		return
	}

	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		t.Errorf("message %s received HTTP %d", id, res.StatusCode)
	}
}

func expectWhatsAppReply(t *testing.T, replies <-chan whatsAppReply, from, id, contains string) string {
	t.Helper()

	select {
	case reply := <-replies:
		if reply.To != "+"+from || reply.Context.MessageID != id || !strings.Contains(reply.Text.Body, contains) {
			t.Fatalf("unexpected WhatsApp reply for %s: %+v", id, reply)
		}

		return reply.Text.Body
	default:
		t.Fatalf("WhatsApp sent no reply for %s", id)
		return ""
	}
}
