package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/lpyaia/llm-clinic-scheduler/internal/application"
	"gorm.io/gorm"
)

var _ application.WhatsAppOnboardingStore = (*Store)(nil)

type whatsappContactAccess struct {
	*Store
	contact   application.WhatsAppContact
	messageID string
}

func (s *Store) WithWhatsAppContact(
	ctx context.Context, contact application.WhatsAppContact, messageID string,
	fn func(application.WhatsAppContactState, application.WhatsAppContactAccess) error,
) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		access := whatsappContactAccess{Store: &Store{db: tx}, contact: contact, messageID: messageID}

		patientID, err := access.lockContact()
		if errors.Is(err, sql.ErrNoRows) {
			insert := tx.Exec(`
				INSERT INTO whatsapp_contacts (phone_number_id, phone) VALUES (?, ?)
				ON CONFLICT (phone_number_id, phone) DO NOTHING`, contact.PhoneNumberID, contact.Phone)
			if insert.Error != nil {
				return insert.Error
			}

			if insert.RowsAffected == 1 {
				return fn(application.WhatsAppContactState{New: true}, access)
			}

			patientID, err = access.lockContact()
		}

		if err != nil {
			return err
		}

		// Read the receipt after acquiring the lock so its snapshot includes the previous turn's writes.
		var receipt struct{ Reply string }
		if err := tx.Raw(`
			SELECT reply FROM whatsapp_onboarding_replies
			WHERE phone_number_id = ? AND phone = ? AND message_id = ?`, contact.PhoneNumberID, contact.Phone,
			messageID).Scan(&receipt).Error; err != nil {
			return err
		}

		return fn(application.WhatsAppContactState{PatientID: patientID, Reply: receipt.Reply}, access)
	})
}

func (a whatsappContactAccess) lockContact() (uuid.UUID, error) {
	var patientID uuid.UUID

	err := a.db.Raw(`
		SELECT patient_id FROM whatsapp_contacts
		WHERE phone_number_id = ? AND phone = ? FOR UPDATE`, a.contact.PhoneNumberID, a.contact.Phone).
		Row().Scan(&patientID)

	return patientID, err
}

func (a whatsappContactAccess) LinkPatient(ctx context.Context, id uuid.UUID) error {
	return a.db.WithContext(ctx).Exec(`
		UPDATE whatsapp_contacts SET patient_id = ? WHERE phone_number_id = ? AND phone = ?`,
		id, a.contact.PhoneNumberID, a.contact.Phone).Error
}

func (a whatsappContactAccess) SaveReply(ctx context.Context, reply string) error {
	return a.db.WithContext(ctx).Exec(`
		INSERT INTO whatsapp_onboarding_replies (phone_number_id, phone, message_id, reply) VALUES (?, ?, ?, ?)`,
		a.contact.PhoneNumberID, a.contact.Phone, a.messageID, reply).Error
}
