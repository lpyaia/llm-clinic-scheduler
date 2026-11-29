package application

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lpyaia/llm-clinic-scheduler/internal/domain"
)

const (
	whatsAppNameExample = "Envie seu nome completo no formato “Nome: Maria da Silva”."
	askWhatsAppName     = "Olá! Vamos iniciar seu cadastro. " + whatsAppNameExample
	retryWhatsAppName   = "Use pelo menos dois nomes, sem números. " + whatsAppNameExample
	whatsAppReady       = "Seu cadastro está pronto. Como posso ajudar com seus agendamentos?"

	namePart = `\p{L}[\p{L}\p{M}]*`
	nameWord = namePart + `(?:[-'’]` + namePart + `)*`
)

var fullNamePattern = regexp.MustCompile(`^` + nameWord + `(?: ` + nameWord + `)+$`)

type WhatsAppContact struct {
	PhoneNumberID string
	Phone         string
}

type WhatsAppContactState struct {
	// New reports whether the current transaction inserted the contact row.
	New       bool
	PatientID uuid.UUID
	// Reply takes precedence over PatientID for a replay of an onboarding message.
	Reply string
}

type WhatsAppContactAccess interface {
	patientRegistration
	LinkPatient(context.Context, uuid.UUID) error
	SaveReply(context.Context, string) error
}

type WhatsAppOnboardingStore interface {
	// WithWhatsAppContact serializes by contact and supplies the saved reply for the given message ID.
	// LinkPatient targets the contact and SaveReply targets the message. Access expires when the callback returns.
	// A nil callback error commits all writes together. An error rolls back all writes and releases the contact.
	WithWhatsAppContact(
		context.Context, WhatsAppContact, string, func(WhatsAppContactState, WhatsAppContactAccess) error,
	) error
}

type WhatsAppOnboarding struct {
	Store WhatsAppOnboardingStore
}

type WhatsAppResolution struct {
	// A reply consumes the message in onboarding. Only an empty reply permits a scheduling turn.
	Reply     string
	Principal domain.Principal
}

// ResolveMessage accepts a contact derived from authenticated WhatsApp metadata.
func (s WhatsAppOnboarding) ResolveMessage(
	ctx context.Context, contact WhatsAppContact, messageID, text string,
) (WhatsAppResolution, error) {
	if !phonePattern.MatchString(contact.Phone) {
		return WhatsAppResolution{}, invalid("Informe telefone E.164 válido.")
	}

	var result WhatsAppResolution

	err := s.Store.WithWhatsAppContact(ctx, contact, messageID,
		func(state WhatsAppContactState, access WhatsAppContactAccess) error {
			var err error

			result, err = resolveWhatsAppContact(ctx, access, state, contact.Phone, text)

			return err
		},
	)
	if err != nil {
		return WhatsAppResolution{}, err
	}

	return result, nil
}

func resolveWhatsAppContact(
	ctx context.Context, access WhatsAppContactAccess, state WhatsAppContactState, phone, text string,
) (WhatsAppResolution, error) {
	if state.Reply != "" {
		return WhatsAppResolution{Reply: state.Reply}, nil
	}

	if state.PatientID != uuid.Nil {
		return WhatsAppResolution{Principal: domain.Principal{PatientID: state.PatientID}}, nil
	}

	var name string

	if !state.New {
		label, value, found := strings.Cut(text, ":")
		name = strings.Join(strings.Fields(value), " ")
		if !found || !strings.EqualFold(strings.TrimSpace(label), "Nome") ||
			utf8.RuneCountInString(name) > 200 || !fullNamePattern.MatchString(name) {
			return WhatsAppResolution{Reply: retryWhatsAppName}, access.SaveReply(ctx, retryWhatsAppName)
		}
	}

	patient, err := access.PatientByPhone(ctx, phone)
	if errors.Is(err, domain.ErrNotFound) {
		if state.New {
			return WhatsAppResolution{Reply: askWhatsAppName}, access.SaveReply(ctx, askWhatsAppName)
		}

		patient, err = registerPatient(ctx, access, name, phone)
	}

	if err != nil {
		return WhatsAppResolution{}, err
	}

	if err := access.LinkPatient(ctx, patient.ID); err != nil {
		return WhatsAppResolution{}, err
	}

	if state.New {
		return WhatsAppResolution{Principal: domain.Principal{PatientID: patient.ID}}, nil
	}

	return WhatsAppResolution{Reply: whatsAppReady}, access.SaveReply(ctx, whatsAppReady)
}
