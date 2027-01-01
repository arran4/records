-- +goose Up
ALTER TABLE contacts ADD COLUMN status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'provisional', 'deleted'));
ALTER TABLE contacts ADD COLUMN phone TEXT NOT NULL DEFAULT '';
ALTER TABLE contacts ADD COLUMN deleted_at TEXT;
ALTER TABLE contacts ADD COLUMN merged_into_contact_id TEXT REFERENCES contacts(id) ON DELETE SET NULL;

CREATE TABLE contact_sources (
    contact_id TEXT NOT NULL REFERENCES contacts(id) ON DELETE CASCADE,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (contact_id, case_id)
);

CREATE INDEX idx_contact_sources_case ON contact_sources(case_id);
CREATE INDEX idx_contacts_merged_into ON contacts(merged_into_contact_id) WHERE merged_into_contact_id IS NOT NULL;

-- +goose Down
DROP INDEX IF EXISTS idx_contacts_merged_into;
DROP INDEX IF EXISTS idx_contact_sources_case;
DROP TABLE IF EXISTS contact_sources;
