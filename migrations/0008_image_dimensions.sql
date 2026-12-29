-- Stage dimensions with a verified PUT. Commit links them to the immutable
-- object in the same transaction that publishes the content version.
CREATE TABLE station.artifact_image_dimensions (
    upload_id uuid PRIMARY KEY,
    organization_id uuid NOT NULL,
    object_id uuid UNIQUE,
    sha256 text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    parser_version integer NOT NULL CHECK (parser_version > 0),
    width integer NOT NULL CHECK (width > 0),
    height integer NOT NULL CHECK (height > 0),
    FOREIGN KEY (organization_id, upload_id)
        REFERENCES station.artifact_uploads(organization_id, upload_id) ON DELETE CASCADE,
    FOREIGN KEY (organization_id, object_id)
        REFERENCES station.artifact_objects(organization_id, object_id) ON DELETE CASCADE
);
