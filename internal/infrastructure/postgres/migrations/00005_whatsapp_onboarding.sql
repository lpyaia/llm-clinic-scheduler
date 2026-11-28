-- +goose Up
CREATE TABLE whatsapp_contacts (
    phone_number_id text NOT NULL,
    phone text NOT NULL CHECK (phone ~ '^\+[1-9][0-9]{7,14}$'),
    patient_id uuid REFERENCES patients(id),
    PRIMARY KEY (phone_number_id, phone)
);

CREATE TABLE whatsapp_onboarding_replies (
    phone_number_id text NOT NULL,
    phone text NOT NULL,
    message_id text NOT NULL,
    reply text NOT NULL,
    PRIMARY KEY (phone_number_id, phone, message_id),
    FOREIGN KEY (phone_number_id, phone) REFERENCES whatsapp_contacts(phone_number_id, phone)
);

-- +goose Down
DROP TABLE whatsapp_onboarding_replies;
DROP TABLE whatsapp_contacts;
