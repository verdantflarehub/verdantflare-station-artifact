-- Keep the project window and active leases intact. A draft and project
-- may have equal UUIDs, but never share a claim or a recent lookup.
ALTER TABLE station.artifact_media_claims
    ALTER COLUMN project_id DROP NOT NULL,
    ADD COLUMN world_draft_id uuid,
    ADD CONSTRAINT artifact_media_single_scope CHECK
      ((project_id IS NULL) <> (world_draft_id IS NULL));

CREATE UNIQUE INDEX artifact_draft_media_active ON station.artifact_media_claims
    (organization_id,created_by,world_draft_id,sha256,size)
    WHERE state='active' AND world_draft_id IS NOT NULL;

CREATE TABLE station.artifact_recent_draft_media (
    organization_id uuid NOT NULL,
    created_by uuid NOT NULL,
    world_draft_id uuid NOT NULL,
    sha256 text NOT NULL,
    size bigint NOT NULL,
    touched_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (organization_id,created_by,world_draft_id,sha256,size)
);
CREATE INDEX artifact_recent_draft_media_recency ON station.artifact_recent_draft_media
    (organization_id,created_by,world_draft_id,touched_at DESC,sha256,size);
CREATE INDEX artifact_draft_media_candidates ON station.artifact_versions
    (organization_id,created_by,(source->>'world_draft_id'),sha256,size)
    WHERE source->>'world_draft_id' IS NOT NULL;
