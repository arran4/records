-- +goose Up
ALTER TABLE vendors ADD COLUMN status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'provisional', 'deleted'));
ALTER TABLE vendors ADD COLUMN deleted_at TEXT;
ALTER TABLE vendor_locations ADD COLUMN status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'provisional', 'deleted'));
ALTER TABLE vendor_locations ADD COLUMN deleted_at TEXT;

CREATE TABLE vendor_sources (
    vendor_id TEXT NOT NULL REFERENCES vendors(id) ON DELETE CASCADE,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (vendor_id, case_id)
);

CREATE INDEX idx_vendor_sources_case ON vendor_sources(case_id);

CREATE TABLE vendor_location_sources (
    location_id TEXT NOT NULL REFERENCES vendor_locations(id) ON DELETE CASCADE,
    case_id TEXT NOT NULL REFERENCES cases(id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (location_id, case_id)
);

CREATE INDEX idx_vendor_location_sources_case ON vendor_location_sources(case_id);

-- +goose Down
DROP INDEX IF EXISTS idx_vendor_location_sources_case;
DROP TABLE IF EXISTS vendor_location_sources;
DROP INDEX IF EXISTS idx_vendor_sources_case;
DROP TABLE IF EXISTS vendor_sources;
