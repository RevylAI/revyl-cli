// Command revstack produces the revstack skills this CLI embeds, from the
// pinned release asset that skills/revstack.json names.
//
//	revstack fetch   download, verify and extract the pinned asset into
//	                 internal/revstack/bundle/; skipped when the bundle already
//	                 matches, and offline when the user cache holds that asset. REVSTACK_DIR=<checkout> builds an unpinned bundle
//	                 from a local revstack checkout instead, offline.
//	revstack check   fail unless the bundle is the pinned asset, as a release needs
//	revstack bump    pin --version vX.Y.Z: download it, check it against the
//	                 release's .sha256 asset, rewrite the manifest's version and
//	                 sha256, and fetch it
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/revyl/cli/internal/revstack"
)

const (
	manifestPath    = "skills/revstack.json"
	bundlePath      = "internal/revstack/bundle"
	downloadTimeout = 2 * time.Minute
	maxRedirects    = 5
	maxSumBytes     = 4096
	localDirEnv     = "REVSTACK_DIR"
	// The manifest is committed source, checked out at 0644.
	manifestFileMode os.FileMode = 0o644
)

type options struct {
	root     string
	version  string
	localDir string
	client   *http.Client
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: revstack fetch|check|bump [--root DIR] [--version vX.Y.Z]")
		os.Exit(2)
	}
	flags := flag.NewFlagSet("revstack "+os.Args[1], flag.ExitOnError)
	opts := options{client: newClient(), localDir: os.Getenv(localDirEnv)}
	flags.StringVar(&opts.root, "root", ".", "the revyl-cli directory")
	flags.StringVar(&opts.version, "version", "", "revstack release tag to pin, for bump")
	_ = flags.Parse(os.Args[2:])
	summary, err := run(context.Background(), os.Args[1], opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "revstack:", err)
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, summary)
}

func newClient() *http.Client {
	return &http.Client{
		Timeout: downloadTimeout,
		CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("too many redirects")
			}
			if request.URL.Scheme != "https" {
				return fmt.Errorf("refusing a redirect to non-HTTPS %s", request.URL.Host)
			}
			return nil
		},
	}
}

func run(ctx context.Context, command string, opts options) (string, error) {
	manifestFile := filepath.Join(opts.root, filepath.FromSlash(manifestPath))
	root, err := os.OpenRoot(opts.root)
	if err != nil {
		return "", err
	}
	data, err := root.ReadFile(manifestPath)
	_ = root.Close()
	if err != nil {
		return "", err
	}
	manifest, err := revstack.ParseManifest(data)
	if err != nil {
		return "", err
	}
	bundleDir := filepath.Join(opts.root, filepath.FromSlash(bundlePath))
	switch command {
	case "fetch":
		if opts.localDir != "" {
			return fetchLocal(manifest, bundleDir, opts.localDir)
		}
		return fetch(ctx, opts.client, manifest, bundleDir)
	case "check":
		return check(manifest, bundleDir)
	case "bump":
		return bump(ctx, opts, manifest, manifestFile, bundleDir)
	default:
		return "", fmt.Errorf("unknown command %q; use fetch, check or bump", command)
	}
}

func fetch(ctx context.Context, client *http.Client, manifest revstack.Manifest, bundleDir string) (string, error) {
	if manifest.SHA256 == "" {
		return "", fmt.Errorf("%s pins %s %s without a sha256; once that release is published, run make -C revyl-cli bump-revstack VERSION=%s, or build offline from a checkout with %s=<path>", manifestPath, manifest.Repository, manifest.Version, manifest.Version, localDirEnv)
	}
	if stamp, err := revstack.ReadStamp(os.DirFS(bundleDir)); err == nil && stamp.Matches(manifest) {
		return fmt.Sprintf("revstack %s is already extracted.", manifest.Version), nil
	}
	if archive, ok := readCachedArchive(manifest.SHA256); ok {
		return extract(manifest, bundleDir, archive)
	}
	assetURL, err := manifest.URLFor(manifest.Version)
	if err != nil {
		return "", err
	}
	archive, err := download(ctx, client, assetURL, revstack.MaxArchiveBytes)
	if err != nil {
		return "", fmt.Errorf("download %s %s: %w; check that github.com is reachable, or build offline from a checkout with %s=<path>", manifest.Repository, manifest.Version, err, localDirEnv)
	}
	if got := digest(archive); got != manifest.SHA256 {
		return "", fmt.Errorf("%s %s asset has sha256 %s, but %s pins %s; refusing it. A release asset must never change; if the pin is wrong, fix it with make -C revyl-cli bump-revstack", manifest.Repository, manifest.Version, got, manifestPath, manifest.SHA256)
	}
	if err := writeCachedArchive(manifest.SHA256, archive); err != nil {
		fmt.Fprintf(os.Stderr, "revstack: not caching the %s asset: %v\n", manifest.Version, err)
	}
	return extract(manifest, bundleDir, archive)
}

func archiveCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "revyl", "revstack"), nil
}

func readCachedArchive(sha string) ([]byte, bool) {
	dir, err := archiveCacheDir()
	if err != nil {
		return nil, false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, false
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(sha + ".tar.gz")
	if err != nil {
		return nil, false
	}
	defer func() { _ = file.Close() }()
	archive, err := io.ReadAll(io.LimitReader(file, revstack.MaxArchiveBytes+1))
	if err != nil || int64(len(archive)) > revstack.MaxArchiveBytes || digest(archive) != sha {
		return nil, false
	}
	return archive, true
}

func writeCachedArchive(sha string, archive []byte) error {
	dir, err := archiveCacheDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.WriteFile(sha+".tar.gz", archive, 0o600)
}

func extract(manifest revstack.Manifest, bundleDir string, archive []byte) (string, error) {
	skills, err := revstack.ExtractArchive(archive)
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", manifest.Repository, manifest.Version, err)
	}
	stamp := revstack.Stamp{Repository: manifest.Repository, Version: manifest.Version, SHA256: manifest.SHA256}
	if err := revstack.WriteBundle(bundleDir, skills, stamp); err != nil {
		return "", err
	}
	return fmt.Sprintf("Extracted revstack %s (%s) into %s.", manifest.Version, strings.Join(skills.Names(), ", "), bundlePath), nil
}

func fetchLocal(manifest revstack.Manifest, bundleDir, checkout string) (string, error) {
	root, err := os.OpenRoot(checkout)
	if err != nil {
		return "", fmt.Errorf("%s: %w", localDirEnv, err)
	}
	defer root.Close()
	skills, err := revstack.ReadDirectory(root.FS())
	if err != nil {
		return "", fmt.Errorf("%s=%s: %w", localDirEnv, checkout, err)
	}
	stamp := revstack.Stamp{Repository: manifest.Repository, Version: revstack.LocalVersion, Unpinned: true}
	if err := revstack.WriteBundle(bundleDir, skills, stamp); err != nil {
		return "", err
	}
	return fmt.Sprintf("WARNING: built an UNPINNED revstack bundle (%s) from %s, not %s %s. Never release this build; unset %s and run make -C revyl-cli revstack to restore the pin.", strings.Join(skills.Names(), ", "), checkout, manifest.Repository, manifest.Version, localDirEnv), nil
}

func check(manifest revstack.Manifest, bundleDir string) (string, error) {
	stamp, err := revstack.ReadStamp(os.DirFS(bundleDir))
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s has no revstack skills; run make -C revyl-cli revstack", bundlePath)
	}
	if err != nil {
		return "", err
	}
	if stamp.Unpinned {
		return "", fmt.Errorf("%s holds an unpinned revstack bundle from a local checkout; unset %s and run make -C revyl-cli revstack", bundlePath, localDirEnv)
	}
	if !stamp.Matches(manifest) {
		return "", fmt.Errorf("%s holds revstack %s, but %s pins %s; run make -C revyl-cli revstack", bundlePath, stamp.Version, manifestPath, manifest.Version)
	}
	return fmt.Sprintf("revstack %s (%s) matches %s.", stamp.Version, strings.Join(stamp.Skills, ", "), manifestPath), nil
}

func bump(ctx context.Context, opts options, manifest revstack.Manifest, manifestFile, bundleDir string) (string, error) {
	assetURL, err := manifest.URLFor(opts.version)
	if err != nil {
		return "", fmt.Errorf("pass VERSION=vX.Y.Z: %w", err)
	}
	archive, err := download(ctx, opts.client, assetURL, revstack.MaxArchiveBytes)
	if err != nil {
		return "", fmt.Errorf("download %s %s: %w; check that the release is published", manifest.Repository, opts.version, err)
	}
	sum, err := download(ctx, opts.client, assetURL+".sha256", maxSumBytes)
	if err != nil {
		return "", fmt.Errorf("download the %s %s .sha256 asset: %w", manifest.Repository, opts.version, err)
	}
	published, err := parseSum(sum)
	if err != nil {
		return "", err
	}
	got := digest(archive)
	if got != published {
		return "", fmt.Errorf("%s %s asset has sha256 %s, but its .sha256 asset says %s; refusing to pin it", manifest.Repository, opts.version, got, published)
	}
	manifest.Version, manifest.SHA256 = opts.version, got
	summary, err := extract(manifest, bundleDir, archive)
	if err != nil {
		return "", err
	}
	if err := writeFileAtomic(manifestFile, manifest.Encode()); err != nil {
		return "", err
	}
	return fmt.Sprintf("Pinned %s %s (sha256 %s) in %s.\n%s", manifest.Repository, opts.version, got, manifestPath, summary), nil
}

func parseSum(data []byte) (string, error) {
	line, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(line)
	if len(fields) == 0 || len(fields[0]) != sha256.Size*2 {
		return "", fmt.Errorf("the .sha256 asset is not in sha256sum format")
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return "", fmt.Errorf("the .sha256 asset is not in sha256sum format")
	}
	return strings.ToLower(fields[0]), nil
}

func download(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if request.URL.Scheme != "https" {
		return nil, fmt.Errorf("refusing non-HTTPS %s", url)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned HTTP %d", response.Request.URL.Host, response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response is larger than %d bytes", limit)
	}
	return body, nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeFileAtomic(target string, content []byte) error {
	root, err := os.OpenRoot(filepath.Dir(target))
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(target)
	staged := "." + name + ".tmp"
	if err := root.WriteFile(staged, content, manifestFileMode); err != nil {
		return err
	}
	return root.Rename(staged, name)
}
