-- A photo is not a general project file. No general upload, media claim or
-- retention is created, even when the bytes match a public import.
CREATE TABLE station.artifact_tryon_photos (
    consent_id uuid PRIMARY KEY,
    deletion_id uuid NOT NULL UNIQUE,
    organization_id uuid NOT NULL,
    subject_id uuid NOT NULL,
    project_id uuid NOT NULL,
    version_id uuid NOT NULL UNIQUE,
    object_id uuid NOT NULL UNIQUE,
    state text NOT NULL CHECK (state IN ('prepared','hit','revoking','revoked')),
    sha256 text,
    size bigint,
    mime text,
    CHECK ((state IN ('revoking','revoked') AND sha256 IS NULL AND size IS NULL AND mime IS NULL)
        OR (state IN ('prepared','hit') AND sha256 IS NOT NULL AND sha256 ~ '^[0-9a-f]{64}$'
            AND size IS NOT NULL AND size BETWEEN 1 AND 20971520
            AND mime IS NOT NULL AND mime IN ('image/png','image/jpeg','image/webp')))
);
