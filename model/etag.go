package model

import "strings"

// ModelsETagHint identifies which cached ETag an inference response can be
// compared with (Rust #69310 `EtagHint`). A response either advertises the
// whole catalog (`x-models-etag`) or the exact model row it served
// (`x-model-etag`); only a matching catalog ETag can renew the cache TTL.
type ModelsETagHint struct {
	// Catalog is the full catalog ETag when the response advertised one.
	Catalog string
	// ModelSlug is the exact requested model slug the per-model ETag describes.
	ModelSlug string
	// ModelETag is the ETag of that model row.
	ModelETag string
}

// CatalogETagHint builds the hint for a full catalog ETag.
func CatalogETagHint(etag string) ModelsETagHint {
	return ModelsETagHint{Catalog: etag}
}

// ModelETagHintFor builds the hint for the exact model slug a response served.
func ModelETagHintFor(slug string, etag string) ModelsETagHint {
	return ModelsETagHint{ModelSlug: slug, ModelETag: etag}
}

func (h ModelsETagHint) catalogETag() string {
	return strings.TrimSpace(h.Catalog)
}

func (h ModelsETagHint) modelHint() (string, string) {
	return strings.TrimSpace(h.ModelSlug), strings.TrimSpace(h.ModelETag)
}
