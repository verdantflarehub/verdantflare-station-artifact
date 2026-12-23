-- The public ID is derived from the globally unique immutable version_id.
-- Keep a bounded set of content keys, not another copy of their bytes.
CREATE TABLE station.artifact_recent_media (
    organization_id uuid NOT NULL,
    created_by uuid NOT NULL,
    project_id uuid NOT NULL,
    sha256 text NOT NULL,
    size bigint NOT NULL,
    touched_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (organization_id, created_by, project_id, sha256, size)
);
CREATE INDEX artifact_recent_media_recency ON station.artifact_recent_media
    (organization_id, created_by, project_id, touched_at DESC, sha256, size);
CREATE INDEX artifact_media_candidates ON station.artifact_versions
    (organization_id, created_by, (source->>'project_id'), sha256, size);

WITH last_seen AS (
    SELECT organization_id, created_by, (source->>'project_id')::uuid AS project_id,
           sha256, size, max(created_at) AS touched_at
    FROM station.artifact_versions
    WHERE source->>'project_id' ~ '^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$'
      AND size > 0 AND lower(mime) ~ '^(image|video|audio|model)/'
    GROUP BY 1,2,3,4,5
), ranked AS (
    SELECT *, row_number() OVER (PARTITION BY organization_id,created_by,project_id
                                  ORDER BY touched_at DESC,sha256,size) AS pos FROM last_seen
)
INSERT INTO station.artifact_recent_media
SELECT organization_id,created_by,project_id,sha256,size,touched_at FROM ranked WHERE pos <= 2000;

-- Only media imports opt in. Ordinary writes and distinct generation orders
-- keep their original identities even when they happen to yield the same bytes.
CREATE TABLE station.artifact_media_claims (
    upload_id uuid PRIMARY KEY REFERENCES station.artifact_uploads(upload_id),
    organization_id uuid NOT NULL,
    created_by uuid NOT NULL,
    project_id uuid NOT NULL,
    sha256 text NOT NULL,
    size bigint NOT NULL,
    state text NOT NULL DEFAULT 'active' CHECK (state IN ('active','superseded','committed')),
    expires_at timestamptz NOT NULL DEFAULT clock_timestamp() + interval '15 minutes'
);
CREATE UNIQUE INDEX artifact_media_active ON station.artifact_media_claims
    (organization_id,created_by,project_id,sha256,size) WHERE state='active';

-- Persist request fingerprints even on a hit so retries cannot change input.
CREATE TABLE station.artifact_media_requests (
    organization_id uuid NOT NULL,
    created_by uuid NOT NULL,
    write_id uuid NOT NULL,
    request_sha256 text NOT NULL,
    version_id uuid,
    PRIMARY KEY (organization_id,created_by,write_id)
);
