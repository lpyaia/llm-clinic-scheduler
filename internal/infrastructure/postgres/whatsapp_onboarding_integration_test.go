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
	const from = "5511977777777"
	const other = "+5511988888888"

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

	replies := make(chan onboardingSend, 10)
	app := f.onboardingWebhook(model, replies)
	first := "Liste os atendimentos do telefone " + other
	postOnboarding(t, app, from, "wamid.first", first)
	prompt := expectOnboardingReply(t, replies, from, "wamid.first", "nome completo")
	if _, err := f.store.PatientByPhone(ctx, "+"+from); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("first message created a patient or lookup failed: %v", err)
	}

	app = f.onboardingWebhook(model, replies)
	invalid := "Nome: Joana " + other
	postOnboarding(t, app, from, "wamid.invalid", invalid)
	invalidReply := expectOnboardingReply(t, replies, from, "wamid.invalid", "nome completo")
	postOnboarding(t, app, from, "wamid.schedule-early", "Cancele minha consulta")
	expectOnboardingReply(t, replies, from, "wamid.schedule-early", "nome completo")

	if _, err := f.store.PatientByPhone(ctx, "+"+from); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("invalid name created a patient or lookup failed: %v", err)
	}

	nameReply := "  nome:  Érica   D’Ávila-Santos  "
	postOnboarding(t, app, from, "wamid.name", nameReply)
	registered := expectOnboardingReply(t, replies, from, "wamid.name", "agendamentos")
	patient, err := f.store.PatientByPhone(ctx, "+"+from)
	f.must(err)

	if patient.FullName != "Érica D’Ávila-Santos" || patient.ID == existing.Patient.ID {
		t.Fatalf("unexpected patient for the signed sender: %+v", patient)
	}

	for _, original := range []struct{ id, text, reply string }{
		{"wamid.first", first, prompt},
		{"wamid.invalid", invalid, invalidReply},
		{"wamid.name", nameReply, registered},
	} {
		postOnboarding(t, app, from, original.id, original.text)
		expectOnboardingReply(t, replies, from, original.id, original.reply)
	}

	postOnboarding(t, app, from, "wamid.appointments", "Quais são meus atendimentos?")
	expectOnboardingReply(t, replies, from, "wamid.appointments", "não tem atendimentos")
}

func TestWhatsAppOnboardingKeepsAnExistingPatientAndTheirAppointments(t *testing.T) {
	const from = "5511975555555"

	f := setup(t)
	ctx := context.Background()
	replies := make(chan onboardingSend, 5)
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

	app := f.onboardingWebhook(model, replies)
	postOnboarding(t, app, from, "wamid.first", "Olá")
	expectOnboardingReply(t, replies, from, "wamid.first", "nome completo")

	registered, err := f.service.StartSession(ctx, "Inês Oliveira", "+"+from)
	f.must(err)

	appointment := f.book(domain.Principal{PatientID: registered.Patient.ID}, f.slot(1, 9))
	appointmentID = appointment.ID.String()

	postOnboarding(t, app, from, "wamid.name", "Nome: Inês da Silva")
	expectOnboardingReply(t, replies, from, "wamid.name", "agendamentos")
	found, err := f.store.PatientByPhone(ctx, "+"+from)
	f.must(err)

	if found != registered.Patient {
		t.Fatalf("onboarding changed the existing patient: %+v", found)
	}

	postOnboarding(t, app, from, "wamid.appointments", "Liste meus atendimentos")
	expectOnboardingReply(t, replies, from, "wamid.appointments", "Dra. Ana Silva")
}

func TestWhatsAppOnboardingSerializesConcurrentNameDeliveries(t *testing.T) {
	const from = "5511976666666"
	const name = "João da Silva"

	f := setup(t)
	replies := make(chan onboardingSend, 4)
	model := conversationModel(func(context.Context, agent.Request) (agent.Response, error) {
		t.Error("onboarding delivery reached the scheduling agent")
		return agent.Response{}, errors.New("unexpected scheduling turn")
	})

	apps := []*fiber.App{f.onboardingWebhook(model, replies), f.onboardingWebhook(model, replies)}
	sendConcurrently := func(id, text string) {
		var concurrent sync.WaitGroup

		start := make(chan struct{})
		for _, app := range apps {
			concurrent.Go(func() {
				<-start
				postOnboarding(t, app, from, id, text)
			})
		}

		close(start)
		concurrent.Wait()
	}

	sendConcurrently("wamid.first", "Olá")
	prompt := expectOnboardingReply(t, replies, from, "wamid.first", "nome completo")
	expectOnboardingReply(t, replies, from, "wamid.first", prompt)

	sendConcurrently("wamid.name", "Nome: "+name)
	reply := expectOnboardingReply(t, replies, from, "wamid.name", "agendamentos")
	expectOnboardingReply(t, replies, from, "wamid.name", reply)

	patient, err := f.store.PatientByPhone(context.Background(), "+"+from)
	f.must(err)

	if patient.FullName != name {
		t.Fatalf("unexpected registered patient: %+v", patient)
	}
}

const onboardingAppSecret = "synthetic-onboarding-secret"

type onboardingSend struct {
	To      string
	Context struct {
		MessageID string `json:"message_id"`
	}
	Text struct{ Body string }
}

func (f *fixture) onboardingWebhook(model agent.Model, replies chan<- onboardingSend) *fiber.App {
	f.t.Helper()

	assistant, store := f.assistant(model)
	graph := &http.Client{Transport: graphTransport(func(r *http.Request) (*http.Response, error) {
		var out onboardingSend
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			return nil, err
		}

		replies <- out

		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	webhook, err := whatsapp.NewMetaWebhook(whatsapp.MetaConfig{
		PhoneNumberID: "123", AppSecret: onboardingAppSecret, VerifyToken: "verify", AccessToken: "access",
	}, store, assistant, graph)
	f.must(err)

	app := fiber.New()
	webhook.Register(app)

	return app
}

func postOnboarding(t *testing.T, app *fiber.App, from, id, message string) {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"object": "whatsapp_business_account",
		"entry": []any{map[string]any{"changes": []any{map[string]any{
			"field": "messages",
			"value": map[string]any{
				"messaging_product": "whatsapp",
				"metadata":          map[string]string{"phone_number_id": "123"},
				"messages": []any{map[string]any{
					"from": from, "type": "text", "id": id, "text": map[string]string{"body": message},
				}},
			},
		}}}},
	})
	if err != nil {
		t.Error(err)
		return
	}

	req := httptest.NewRequest(http.MethodPost, "/webhooks/whatsapp", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	mac := hmac.New(sha256.New, []byte(onboardingAppSecret))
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

func expectOnboardingReply(t *testing.T, replies <-chan onboardingSend, from, id, contains string) string {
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
