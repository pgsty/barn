package image

import (
	"errors"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/pgsty/barn/internal/failure"
	"github.com/pgsty/barn/internal/fsutil"
)

const CatalogFilename = "catalog.json"

const (
	GlobalRepositoryURL = "https://repo.pigsty.io/barn"
	ChinaRepositoryURL  = "https://repo.pigsty.cc/barn"
)

// DefaultRepositoryURL and MirrorRepositoryURL are variables so tests can
// replace network endpoints without changing the production defaults.
var (
	DefaultRepositoryURL = GlobalRepositoryURL
	MirrorRepositoryURL  = ChinaRepositoryURL
)

// EnvRepository returns the trimmed BARN_REPO environment override, if set.
func EnvRepository() string {
	return strings.TrimSpace(os.Getenv("BARN_REPO"))
}

// HasExplicitRepository reports whether --repo, --mirror, or BARN_REPO
// overrides the built-in global default repository.
func HasExplicitRepository(repository string, mirror bool) bool {
	return strings.TrimSpace(repository) != "" || mirror || EnvRepository() != ""
}

// ResolveRepository applies --repo > --mirror > BARN_REPO > the global
// default. The boolean result records whether the default was overridden,
// which lets the catalog verifier retain the existing custom-repository policy.
func ResolveRepository(repository string, mirror bool) (string, bool, error) {
	repository = strings.TrimSpace(repository)
	explicit := repository != ""
	if repository == "" && mirror {
		repository = MirrorRepositoryURL
		explicit = true
	}
	if repository == "" {
		repository = EnvRepository()
		explicit = repository != ""
	}
	if repository == "" {
		repository = DefaultRepositoryURL
	}
	normalized, err := NormalizeRepository(repository)
	return normalized, explicit, err
}

// canonicalOfficialEndpoint matches either official production repository URL,
// normalizing default port :443, case, trailing dot, and trailing slash.
func canonicalOfficialEndpoint(value string) (string, bool) {
	normalized, err := NormalizeRepository(value)
	if err != nil || normalized == "" {
		return "", false
	}
	parsed, err := url.Parse(normalized)
	if err != nil || parsed.Scheme != "https" || (parsed.Port() != "" && parsed.Port() != "443") || path.Clean(parsed.Path) != "/barn" {
		return "", false
	}
	switch strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".") {
	case "repo.pigsty.io":
		return GlobalRepositoryURL, true
	case "repo.pigsty.cc":
		return ChinaRepositoryURL, true
	default:
		return "", false
	}
}

func isOfficialRepository(value string) bool {
	_, ok := canonicalOfficialEndpoint(value)
	return ok
}

// RepositoryAllowsUnsigned reports whether an explicitly selected repository
// may rely on local ownership or HTTPS rather than a detached trusted
// signature. Both official production repositories remain in the signed trust
// domain even when a user spells either URL explicitly.
func RepositoryAllowsUnsigned(value string) bool {
	normalized, err := NormalizeRepository(value)
	if err != nil || normalized == "" {
		return false
	}
	if isOfficialRepository(normalized) {
		return false
	}
	parsed, _ := url.Parse(normalized)
	return parsed.Scheme == "" || parsed.Scheme == "https"
}

func NormalizeRepository(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	parsed, err := url.Parse(value)
	if err == nil && parsed.Scheme != "" {
		if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", failure.New(failure.Usage, errors.New("image repository must be an absolute HTTP(S) URL without credentials, query, or fragment, or a local directory"))
		}
		parsed.Path = strings.TrimSuffix(parsed.Path, "/")
		return parsed.String(), nil
	}
	if strings.Contains(value, "://") {
		return "", failure.New(failure.Usage, errors.New("image repository URL is invalid"))
	}
	local, err := fsutil.UserPath(value, "")
	if err != nil {
		return "", failure.New(failure.Usage, err)
	}
	return local, nil
}

func RepositoryCatalogSource(repository string) (string, error) {
	repository, err := NormalizeRepository(repository)
	if err != nil || repository == "" {
		return "", err
	}
	parsed, _ := url.Parse(repository)
	if parsed.Scheme != "" {
		parsed.Path = path.Join(parsed.Path, CatalogFilename)
		return parsed.String(), nil
	}
	return filepath.Join(repository, CatalogFilename), nil
}

func RepositoryArtifactSource(repository, filename string) (string, error) {
	repository, err := NormalizeRepository(repository)
	if err != nil || repository == "" {
		return "", err
	}
	if !safeRepositoryFile(filename) {
		return "", errors.New("image repository artifact path is unsafe")
	}
	parsed, _ := url.Parse(repository)
	if parsed.Scheme != "" {
		parsed.Path = path.Join(parsed.Path, filename)
		return parsed.String(), nil
	}
	return filepath.Join(repository, filepath.FromSlash(filename)), nil
}
