// Package image owns Barn image references, signed catalogs, repository
// authoring, and the verified local image store.
package image

import (
	_ "embed"
	"fmt"
	"time"
)

type Entry struct {
	Alias        string   `json:"alias"`
	Channel      string   `json:"channel,omitempty"`
	Channels     []string `json:"channels,omitempty"`
	Release      string   `json:"release"`
	Arch         string   `json:"arch"`
	File         string   `json:"file"`
	CacheFile    string   `json:"-"`
	Upstream     string   `json:"upstream,omitempty"`
	SHA256       string   `json:"sha256"`
	Format       string   `json:"format"`
	ArtifactSize int64    `json:"artifact_size"`
	VirtualSize  int64    `json:"virtual_size"`
	SourceUser   string   `json:"source_user,omitempty"`
	Boot         string   `json:"boot"`
	Status       string   `json:"status"`
	Provenance   string   `json:"provenance,omitempty"`
}

//go:embed default-catalog.json
var embeddedCatalogBytes []byte

var embeddedManifestGeneratedAt = time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)

func EmbeddedCatalog() Catalog {
	catalog, err := strictCatalog(embeddedCatalogBytes)
	if err != nil {
		panic(fmt.Sprintf("invalid embedded image catalog: %v", err))
	}
	return catalog
}

func EmbeddedCatalogBytes() ([]byte, error) {
	return append([]byte(nil), embeddedCatalogBytes...), nil
}

func CanonicalAlias(alias string) string {
	canonical, _ := ResolveAlias(alias)
	return canonical
}

// ResolveReference normalizes a built-in alias while preserving its stable
// channel or explicit version selector and returning any guest architecture
// implied by an architecture-specific alias (such as el10a or u24x). Unknown
// custom-repository names remain intact for runtime catalog resolution.
func ResolveReference(value string) (ResolvedReference, error) {
	ref, err := ParseReference(value)
	if err != nil {
		return ResolvedReference{}, err
	}
	if ref.Image == "" {
		ref.Image = EmbeddedCatalog().Defaults.Image
	}
	canonical, arch := ResolveAlias(ref.Image)
	ref.Image = canonical
	return ResolvedReference{Reference: ref.String(), Arch: arch}, nil
}
