// Package revstack holds the revstack skills this CLI build embeds and the
// rules for producing them. RevylAI/revstack stays the source: the committed
// manifest, skills/revstack.json, pins one release asset by version and
// SHA-256, and `make -C revyl-cli revstack` (cmd/revstack) downloads, checks
// and extracts it into bundle/, which Git ignores and go:embed reads. A build
// that skipped that step embeds no revstack skills and reports it.
package revstack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// BundleName names the revstack skills as one installable set.
	BundleName = "revstack"
	// StampFile records which asset the bundle was extracted from.
	StampFile = "stamp.json"
	// LocalVersion is the version a bundle built from a local checkout carries.
	LocalVersion = "local"

	skillFileName = "SKILL.md"
	// MaxArchiveBytes caps a downloaded release asset.
	MaxArchiveBytes     = 32 << 20
	maxExtractedBytes   = 64 << 20
	maxFileBytes        = 1 << 20
	maxSkillDescription = 1024
)

var (
	versionPattern   = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	repoPattern      = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)
	sha256Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	skillNamePattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	segmentPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// Manifest is the committed pin, revyl-cli/skills/revstack.json.
type Manifest struct {
	Repository string `json:"repository"`
	Version    string `json:"version"`
	// AssetURL is a template with {repository}, {version} (the tag, vX.Y.Z)
	// and {number} (X.Y.Z).
	AssetURL string `json:"asset_url"`
	SHA256   string `json:"sha256"`
}

// ParseManifest decodes and validates a manifest. SHA256 may be empty until
// the pinned version is published; DownloadURL and Verify refuse it then.
func ParseManifest(data []byte) (Manifest, error) {
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("parse revstack manifest: %w", err)
	}
	if !repoPattern.MatchString(manifest.Repository) {
		return manifest, fmt.Errorf("revstack manifest repository %q must be owner/name", manifest.Repository)
	}
	if !versionPattern.MatchString(manifest.Version) {
		return manifest, fmt.Errorf("revstack manifest version %q must be a vX.Y.Z tag", manifest.Version)
	}
	if manifest.SHA256 != "" && !sha256Pattern.MatchString(manifest.SHA256) {
		return manifest, fmt.Errorf("revstack manifest sha256 must be 64 lowercase hex characters")
	}
	if _, err := manifest.urlFor(manifest.Version); err != nil {
		return manifest, err
	}
	return manifest, nil
}

// Encode returns the manifest as committed: indented JSON with a newline.
func (m Manifest) Encode() []byte {
	encoded, _ := json.MarshalIndent(m, "", "  ")
	return append(encoded, '\n')
}

// URLFor expands AssetURL for version.
func (m Manifest) URLFor(version string) (string, error) {
	if !versionPattern.MatchString(version) {
		return "", fmt.Errorf("revstack version %q must be a vX.Y.Z tag", version)
	}
	return m.urlFor(version)
}

func (m Manifest) urlFor(version string) (string, error) {
	expanded := strings.NewReplacer("{repository}", m.Repository, "{version}", version, "{number}", strings.TrimPrefix(version, "v")).Replace(m.AssetURL)
	parsed, err := url.Parse(expanded)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || strings.Contains(expanded, "{") {
		return "", fmt.Errorf("revstack manifest asset_url must expand to an https URL, got %q", expanded)
	}
	return expanded, nil
}

// Stamp records what bundle/ holds. Unpinned marks a bundle built from a
// local revstack checkout instead of the pinned release asset.
type Stamp struct {
	Repository string   `json:"repository"`
	Version    string   `json:"version"`
	SHA256     string   `json:"sha256,omitempty"`
	Unpinned   bool     `json:"unpinned,omitempty"`
	Skills     []string `json:"skills"`
}

// Source names where the bundle came from, such as RevylAI/revstack@v0.1.0.
func (s Stamp) Source() string {
	if s.Unpinned {
		return s.Repository + "@" + LocalVersion + " (unpinned)"
	}
	return s.Repository + "@" + s.Version
}

// Matches reports whether a pinned stamp was extracted from manifest's asset.
func (s Stamp) Matches(manifest Manifest) bool {
	return !s.Unpinned && s.Repository == manifest.Repository && s.Version == manifest.Version && manifest.SHA256 != "" && s.SHA256 == manifest.SHA256
}

// ReadStamp reads and validates the stamp of a bundle, checking that every
// skill it lists is present.
func ReadStamp(bundle fs.FS) (Stamp, error) {
	var stamp Stamp
	data, err := fs.ReadFile(bundle, StampFile)
	if err != nil {
		return stamp, err
	}
	if err := json.Unmarshal(data, &stamp); err != nil {
		return stamp, fmt.Errorf("parse revstack %s: %w", StampFile, err)
	}
	if !repoPattern.MatchString(stamp.Repository) || stamp.Version == "" || len(stamp.Skills) == 0 {
		return stamp, fmt.Errorf("revstack %s is incomplete", StampFile)
	}
	for _, name := range stamp.Skills {
		if !skillNamePattern.MatchString(name) {
			return stamp, fmt.Errorf("revstack %s lists an invalid skill name %q", StampFile, name)
		}
		if _, err := fs.Stat(bundle, path.Join(name, skillFileName)); err != nil {
			return stamp, fmt.Errorf("revstack skill %s is missing from the bundle: %w", name, err)
		}
	}
	return stamp, nil
}

//go:embed all:bundle
var embedded embed.FS

// Embedded returns the bundle this build embeds, rooted at bundle/.
func Embedded() fs.FS {
	sub, err := fs.Sub(embedded, "bundle")
	if err != nil {
		panic(err)
	}
	return sub
}

// Skills maps each skill name to its files, keyed by path inside the skill.
type Skills map[string]map[string][]byte

// Names returns the skill names in sorted order.
func (s Skills) Names() []string {
	names := make([]string, 0, len(s))
	for name := range s {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// ExtractArchive reads the skills of a revstack release asset: a gzip tar with
// skills/<name>/** at its root. It keeps every regular file there except each
// skill's README.md and images/, refuses links, unsafe paths and oversized
// entries, validates each SKILL.md and marks it metadata.internal.
func ExtractArchive(archive []byte) (Skills, error) {
	compressed, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("read revstack archive: %w", err)
	}
	defer compressed.Close()
	reader := tar.NewReader(io.LimitReader(compressed, maxExtractedBytes))
	extracted := Skills{}
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read revstack archive: %w", err)
		}
		switch header.Typeflag {
		case tar.TypeXGlobalHeader:
			continue
		case tar.TypeDir, tar.TypeReg:
		default:
			return nil, fmt.Errorf("revstack archive entry %q is not a regular file or directory", header.Name)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(header.Name, "./"), "/")
		if name == "" || name == "." {
			continue
		}
		if strings.Contains(name, `\`) || !fs.ValidPath(name) {
			return nil, fmt.Errorf("revstack archive entry %q has an unsafe path", header.Name)
		}
		if header.Typeflag == tar.TypeDir {
			continue
		}
		skill, relative, ok := keptPath(name)
		if !ok {
			continue
		}
		if header.Size > maxFileBytes {
			return nil, fmt.Errorf("revstack archive entry %q is larger than %d bytes", header.Name, maxFileBytes)
		}
		content, err := io.ReadAll(reader)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", header.Name, err)
		}
		if extracted[skill] == nil {
			extracted[skill] = map[string][]byte{}
		}
		extracted[skill][relative] = content
	}
	return finish(extracted)
}

// ReadDirectory reads the skills of a local revstack checkout, rooted at the
// checkout, with the same rules as ExtractArchive.
func ReadDirectory(checkout fs.FS) (Skills, error) {
	extracted := Skills{}
	err := fs.WalkDir(checkout, "skills", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		skill, relative, ok := keptPath(name)
		if !ok {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("revstack %s is not a regular file", name)
		}
		if info.Size() > maxFileBytes {
			return fmt.Errorf("revstack %s is larger than %d bytes", name, maxFileBytes)
		}
		content, err := fs.ReadFile(checkout, name)
		if err != nil {
			return err
		}
		if extracted[skill] == nil {
			extracted[skill] = map[string][]byte{}
		}
		extracted[skill][relative] = content
		return nil
	})
	if err != nil {
		return nil, err
	}
	return finish(extracted)
}

func finish(extracted Skills) (Skills, error) {
	if len(extracted) == 0 {
		return nil, fmt.Errorf("revstack source has no skills/<name>/SKILL.md packages")
	}
	for name, files := range extracted {
		if err := validateSkill(name, files); err != nil {
			return nil, err
		}
		marked, err := markInternal(files[skillFileName])
		if err != nil {
			return nil, fmt.Errorf("skills/%s/%s: %w", name, skillFileName, err)
		}
		files[skillFileName] = marked
	}
	return extracted, nil
}

// keptPath maps a path inside the revstack tree to its skill and its path
// inside that skill, for the files a bundle keeps.
func keptPath(name string) (string, string, bool) {
	parts := strings.Split(name, "/")
	if len(parts) < 3 || parts[0] != "skills" || !skillNamePattern.MatchString(parts[1]) || len(parts[1]) > 64 {
		return "", "", false
	}
	for _, segment := range parts[2:] {
		if !segmentPattern.MatchString(segment) {
			return "", "", false
		}
	}
	inside := strings.Join(parts[2:], "/")
	if inside == "README.md" || parts[2] == "images" {
		return "", "", false
	}
	return parts[1], inside, true
}

func validateSkill(name string, files map[string][]byte) error {
	content, ok := files[skillFileName]
	if !ok {
		return fmt.Errorf("revstack skills/%s has no %s", name, skillFileName)
	}
	frontmatter, _, err := splitFrontmatter(content)
	if err != nil {
		return fmt.Errorf("revstack skills/%s/%s: %w", name, skillFileName, err)
	}
	var fields struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(frontmatter), &fields); err != nil {
		return fmt.Errorf("revstack skills/%s/%s frontmatter: %w", name, skillFileName, err)
	}
	if fields.Name != name {
		return fmt.Errorf("revstack skills/%s/%s needs name: %s", name, skillFileName, name)
	}
	if fields.Description == "" || len(fields.Description) > maxSkillDescription {
		return fmt.Errorf("revstack skills/%s/%s needs a description of 1 to %d characters", name, skillFileName, maxSkillDescription)
	}
	if metadata, ok := files["metadata.json"]; ok && !json.Valid(metadata) {
		return fmt.Errorf("revstack skills/%s/metadata.json is not valid JSON", name)
	}
	return nil
}

func splitFrontmatter(content []byte) (string, string, error) {
	parts := strings.SplitN(string(content), "---\n", 3)
	if len(parts) != 3 || parts[0] != "" {
		return "", "", fmt.Errorf("has no frontmatter")
	}
	return parts[1], parts[2], nil
}

// markInternal adds metadata.internal: true to a SKILL.md frontmatter, so the
// CLI repository's npx skills add and the docs' agent-skills index keep
// offering only the CLI's default skills. Every other byte stays as revstack
// wrote it.
func markInternal(content []byte) ([]byte, error) {
	frontmatter, body, err := splitFrontmatter(content)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(frontmatter, "\n") {
		frontmatter += "\n"
	}
	lines := strings.Split(strings.TrimSuffix(frontmatter, "\n"), "\n")
	for i, line := range lines {
		if strings.TrimRight(line, " ") != "metadata:" {
			continue
		}
		for _, nested := range lines[i+1:] {
			if !strings.HasPrefix(nested, " ") {
				break
			}
			if strings.HasPrefix(strings.TrimLeft(nested, " "), "internal:") {
				return nil, fmt.Errorf("already sets metadata.internal")
			}
		}
		lines = slices.Insert(lines, i+1, "  internal: true")
		return []byte("---\n" + strings.Join(lines, "\n") + "\n---\n" + body), nil
	}
	return []byte("---\n" + frontmatter + "metadata:\n  internal: true\n---\n" + body), nil
}
