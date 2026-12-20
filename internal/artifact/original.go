package artifact

import (
	"context"
	"regexp"

	"github.com/jackc/pgx/v5"
)

// The domain service owns the order and checks user access. Source.RunID is
// the stable order ID, never a provider URL, credential or transient attempt.
type OriginalRequest struct {
	Upload   PrepareRequest `json:"upload"`
	OutputID string         `json:"output_id"`
}

var generationKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func (s *Service) PrepareOriginal(ctx context.Context, p Principal, r OriginalRequest) (Upload, error) {
	u := r.Upload
	if u.Source.Kind != "task_output" || u.ArtifactID != "" || u.Size <= 0 || !generationKey.MatchString(u.Source.RunID) || !generationKey.MatchString(r.OutputID) {
		return Upload{}, ErrInvalid
	}
	return s.prepare(ctx, p, u, r.OutputID, r)
}

// originalUpload serializes the business key separately from the transport
// write ID. A retry may have a new write ID, but must match all source facts.
func originalUpload(ctx context.Context, tx pgx.Tx, p Principal, r PrepareRequest, output string) (Upload, error) {
	key := []string{p.OrganizationID, r.Source.ServiceID, r.Source.RunID, output}
	digest, err := fingerprint(key)
	if err != nil {
		return Upload{}, err
	}
	if err = lockKey(ctx, tx, "original:"+digest); err != nil {
		return Upload{}, err
	}
	u, err := scanUpload(tx.QueryRow(ctx, "SELECT "+uploadColumns+` FROM station.artifact_uploads
 WHERE organization_id=$1 AND version_id=(SELECT version_id FROM station.artifact_generation_originals
 WHERE organization_id=$1 AND service_id=$2 AND order_id=$3 AND output_id=$4)`, key[0], key[1], key[2], key[3]))
	if err != nil {
		return Upload{}, err
	}
	if u.CreatedBy != p.SubjectID || u.Source.ProjectID != r.Source.ProjectID {
		return Upload{}, ErrForbidden
	}
	if u.Source != r.Source || u.SHA256 != r.SHA256 || u.Size != r.Size || u.MIME != r.MIME {
		return Upload{}, ErrConflict
	}
	return u, nil
}
