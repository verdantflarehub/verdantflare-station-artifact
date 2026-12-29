package artifact

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"image/png"

	"github.com/jackc/pgx/v5"
	"golang.org/x/image/webp"
)

const imageHeaderLimit = 256 << 10
const imageParserVersion = 1

type ImageDimensions struct {
	Width, Height int
}

// Tee only the prefix. Storage consumes and verifies the full stream before
// this prefix can be used. Do not read the object back on retry or quote.
type imageHeader []byte

func (h *imageHeader) Write(p []byte) (int, error) {
	n := min(len(p), imageHeaderLimit-len(*h))
	*h = append(*h, p[:n]...)
	return len(p), nil
}

func dimensionCandidate(u Upload) bool {
	return u.Source.ProjectID != "" && (u.MIME == "image/png" || u.MIME == "image/jpeg" || u.MIME == "image/webp")
}

// PhotoCraft uses Pillow's raw pixel grid, without EXIF orientation.
func (h imageHeader) dimensions(mime string, size int64) ImageDimensions {
	var cfg image.Config
	var err error
	r := bytes.NewReader(h)
	switch mime {
	case "image/png":
		cfg, err = png.DecodeConfig(r)
	case "image/jpeg":
		cfg, err = jpeg.DecodeConfig(r)
	case "image/webp":
		if len(h) < 20 || int64(binary.LittleEndian.Uint32(h[4:8]))+8 != size {
			return ImageDimensions{}
		}
		cfg, err = webp.DecodeConfig(r)
	default:
		return ImageDimensions{}
	}
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return ImageDimensions{}
	}
	return ImageDimensions{cfg.Width, cfg.Height}
}

func (h imageHeader) stage(ctx context.Context, tx pgx.Tx, u Upload) error {
	d := h.dimensions(u.MIME, u.Size)
	if d.Width == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO station.artifact_image_dimensions
        (upload_id,organization_id,sha256,parser_version,width,height)
        VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (upload_id) DO NOTHING`,
		u.UploadID, u.OrganizationID, u.SHA256, imageParserVersion, d.Width, d.Height)
	return err
}

func (s *Service) imageDimensions(ctx context.Context, v Version) (int64, ImageDimensions, error) {
	var d ImageDimensions
	err := s.db.QueryRow(ctx, `SELECT width,height FROM station.artifact_image_dimensions
        WHERE organization_id=$1 AND object_id=$2 AND sha256=$3 AND parser_version=$4`,
		v.OrganizationID, v.ObjectID, v.SHA256, imageParserVersion).Scan(&d.Width, &d.Height)
	if errors.Is(err, pgx.ErrNoRows) {
		return v.Size, ImageDimensions{}, nil
	}
	return v.Size, d, err
}
