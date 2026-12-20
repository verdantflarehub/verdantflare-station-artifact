-- Reserve one immutable upload before any bytes are written. The version ID
-- already exists in artifact_uploads, including during interrupted commits.
CREATE TABLE station.artifact_generation_originals (
    organization_id uuid NOT NULL,
    service_id text NOT NULL,
    order_id text NOT NULL,
    output_id text NOT NULL,
    version_id uuid NOT NULL UNIQUE REFERENCES station.artifact_uploads(version_id),
    PRIMARY KEY (organization_id, service_id, order_id, output_id)
);

CREATE TRIGGER artifact_generation_originals_immutable
    BEFORE UPDATE OR DELETE OR TRUNCATE ON station.artifact_generation_originals
    FOR EACH STATEMENT EXECUTE FUNCTION station.artifact_reject_mutation();

-- An older service must also fail before it removes the physical object.
CREATE FUNCTION station.artifact_keep_original() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM station.artifact_generation_originals WHERE version_id = OLD.version_id) THEN
        RAISE EXCEPTION 'CONTENT_RETAINED' USING ERRCODE = '23503';
    END IF;
    RETURN OLD;
END;
$$;
CREATE TRIGGER artifact_versions_keep_original BEFORE DELETE ON station.artifact_versions
    FOR EACH ROW EXECUTE FUNCTION station.artifact_keep_original();
