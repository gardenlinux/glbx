// Package importer imports a Debian source package into the working tree. It
// resolves the highest version from the signed Sources index, downloads and
// hash-verifies each source file into the object store, extracts the packaging,
// and writes the sources.yml that pins each upstream archive by hash and
// retrieval location.
//
// By default the import is recorded as a commit on the package's independent
// upstream lineage: a first import is an orphan commit, each later import is
// parented on the previous import, and the commit is built entirely through git
// plumbing against a throwaway index so the working tree is never disturbed. The
// caller merges that commit into the current branch. In --no-git-history mode
// (or outside a git repository) the packaging is written directly into
// pkgs/<name>/ with no commit.
package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/gardenlinux/glbx/internal/debian/aptrepo"
	"github.com/gardenlinux/glbx/internal/debian/deb822"
	"github.com/gardenlinux/glbx/internal/debian/version"
	"github.com/gardenlinux/glbx/internal/log"
	"github.com/gardenlinux/glbx/internal/objstore"
	"github.com/gardenlinux/glbx/internal/stream"
)

// ImportConfig holds configuration for a source package import operation.
type ImportConfig struct {
	Ctx       context.Context
	Store     *objstore.Store
	RepoURL   string
	Dist      string
	Keyring   string
	OutputDir string

	// UpdateTag is the auto-update source recorded in the import commit's
	// metadata block. Empty defaults to "debian:" + Dist. Decoupling it from
	// Dist lets an import pull its bytes from one place (e.g. a Debian snapshot
	// frozen at a point in time) while recording the logical series it tracks, so
	// the resulting commit is indistinguishable in lineage terms from a normal
	// import of that series.
	UpdateTag string

	// SnapshotBase is the hash-addressed snapshot file endpoint recorded as a
	// secondary retrieval URL for each imported file. Empty uses
	// aptrepo.DefaultSnapshotBase.
	SnapshotBase string

	NoVerify   bool
	Cookie     string
	HTTPClient *http.Client

	// GitHistory records the import as a commit on the package's upstream
	// lineage when OutputDir is a git repository. When false (or when OutputDir
	// is not a git repository) the packaging is written directly into
	// pkgs/<name>/ instead.
	GitHistory bool

	// SubDir is the working-tree subtree the import lands in (<subdir>/<name>/),
	// also the path its lineage is recorded under. Empty defaults to "pkgs". A
	// tooling import sets "images.d/tooling", keeping its lineage and tree fully
	// independent from a same-named shipped import under pkgs/.
	SubDir string
}

// ImportResult contains the results of a successful source package import.
type ImportResult struct {
	Name    string
	Version string
	Format  string
	Sources []SourceEntry // orig tarballs stored

	// Committed is true when the import was recorded as a git commit. CommitHash
	// is that commit, FirstImport reports whether it is the orphan root of the
	// package lineage (which the caller merges with --allow-unrelated-histories),
	// and AlreadyPresent is true when a prior import already pinned this exact
	// version, so nothing was imported.
	Committed      bool
	CommitHash     string
	FirstImport    bool
	AlreadyPresent bool

	// Path is the package's directory relative to the repository root
	// (<subDir>/<name>). Restore is true when the package has import history
	// but its directory is absent from HEAD (it was removed after an earlier
	// import): a plain merge would keep the removal for every file the import
	// did not change, so the caller must take the import commit's tree for
	// Path. When Restore is set and the version is unchanged, CommitHash is the
	// previous import commit itself rather than a new one.
	Path    string
	Restore bool
}

// SourceEntry is one upstream archive stored during import: its filename, its
// content hash, and the retrieval locations recorded in sources.yml.
type SourceEntry struct {
	Name string
	Hash objstore.Hash
	URLs []string
}

// defaults fills in default values for unset configuration fields.
func (cfg *ImportConfig) defaults() {
	if cfg.RepoURL == "" {
		cfg.RepoURL = "https://deb.debian.org/debian"
	}
	if cfg.Dist == "" {
		cfg.Dist = "testing"
	}
	if cfg.Keyring == "" {
		cfg.Keyring = "/usr/share/keyrings/debian-archive-keyring.gpg"
	}
	if cfg.UpdateTag == "" {
		cfg.UpdateTag = "debian:" + cfg.Dist
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = http.DefaultClient
	}
	if cfg.SubDir == "" {
		cfg.SubDir = "pkgs"
	}
}

// Import fetches and imports a Debian source package from an APT repository.
// It downloads the InRelease file, verifies its GPG signature, finds the
// requested package in the Sources index, downloads all source files, and
// extracts the packaging. In git-history mode it records the import as a commit
// on the package's upstream lineage (leaving the merge to the caller); a prior
// import of the exact same version short-circuits before any download.
func Import(cfg ImportConfig, packageName string) (*ImportResult, error) {
	cfg.defaults()

	if cfg.Store == nil {
		return nil, fmt.Errorf("importer: Store is required")
	}
	if cfg.OutputDir == "" {
		return nil, fmt.Errorf("importer: OutputDir is required")
	}
	if packageName == "" {
		return nil, fmt.Errorf("importer: package name is required")
	}

	l := log.From(cfg.Ctx, log.Importer)

	// Resolve whether the import is recorded on the git lineage. A requested
	// git import against a non-repository falls back to a direct write with one
	// warning; direct mode is silent.
	gitMode := cfg.GitHistory && isGitRepo(cfg.OutputDir)
	if cfg.GitHistory && !gitMode {
		l.Warn("%s is not a git repository; writing %s/%s directly without import history", cfg.OutputDir, cfg.SubDir, packageName)
	}

	idx, err := loadSourceIndex(cfg)
	if err != nil {
		return nil, err
	}

	srcPkg, err := idx.highest(packageName)
	if err != nil {
		return nil, fmt.Errorf("importer: %w", err)
	}

	// In git mode, locate the previous import before downloading: an unchanged
	// version is a no-op, and its commit becomes the parent of the new import.
	var parent *importCommit
	if gitMode {
		parent, err = findPreviousImport(cfg.OutputDir, cfg.SubDir, srcPkg.Name)
		if err != nil {
			return nil, fmt.Errorf("importer: %w", err)
		}
		// A package with import history whose directory is gone from HEAD was
		// removed after an earlier import: re-importing it must bring the full
		// tree back, not just what changed upstream since then.
		restore := parent != nil && !pathInHEAD(cfg.OutputDir, path.Join(cfg.SubDir, srcPkg.Name))
		if parent != nil && parent.Version == srcPkg.Version {
			if restore {
				l.Info("%s %s was imported before but is absent from HEAD; restoring it from import %s", srcPkg.Name, srcPkg.Version, parent.Hash)
				return &ImportResult{
					Name:       srcPkg.Name,
					Version:    srcPkg.Version,
					Format:     srcPkg.Format,
					Committed:  true,
					CommitHash: parent.Hash,
					Path:       path.Join(cfg.SubDir, srcPkg.Name),
					Restore:    true,
				}, nil
			}
			l.Info("%s %s already present, nothing to do", srcPkg.Name, srcPkg.Version)
			return &ImportResult{
				Name:           srcPkg.Name,
				Version:        srcPkg.Version,
				Format:         srcPkg.Format,
				AlreadyPresent: true,
			}, nil
		}
		if restore {
			l.Info("%s was imported before but is absent from HEAD; the merge will restore its full tree", srcPkg.Name)
		}
	}

	sourceFiles, sourceSHA1, err := downloadSourceFiles(cfg, srcPkg)
	if err != nil {
		return nil, fmt.Errorf("importer: downloading source files: %w", err)
	}

	if !gitMode {
		return extractToTree(cfg, srcPkg, sourceFiles, sourceSHA1)
	}
	res, err := extractAndCommit(cfg, srcPkg, sourceFiles, sourceSHA1, parent)
	if err != nil {
		return nil, err
	}
	res.Path = path.Join(cfg.SubDir, srcPkg.Name)
	res.Restore = parent != nil && !pathInHEAD(cfg.OutputDir, res.Path)
	return res, nil
}

// sourceIndex is the decompressed main/source Sources index for one repo/dist,
// loaded once so many package lookups reuse one download and one parse. The
// highest-version stanza per package name is parsed lazily on first query.
type sourceIndex struct {
	data   []byte
	byName map[string]*sourcePackage
}

// loadSourceIndex fetches and verifies the InRelease, reads the Sources index
// hash from it, downloads main/source/Sources.gz (served from the object store
// by its content hash on a repeat), decompresses it, and returns an index that
// resolves the highest version for a package name. One load serves any number
// of lookups, so a caller checking many packages fetches and parses the archive
// metadata exactly once.
func loadSourceIndex(cfg ImportConfig) (*sourceIndex, error) {
	cfg.defaults()
	if cfg.Store == nil {
		return nil, fmt.Errorf("importer: Store is required")
	}

	releasePayload, err := aptrepo.FetchInRelease(cfg.Ctx, aptrepo.FetchConfig{
		Store:      cfg.Store,
		RepoURL:    cfg.RepoURL,
		Dist:       cfg.Dist,
		Cookie:     cfg.Cookie,
		Keyring:    cfg.Keyring,
		NoVerify:   cfg.NoVerify,
		HTTPClient: cfg.HTTPClient,
		Component:  log.Importer,
	})
	if err != nil {
		return nil, fmt.Errorf("importer: %w", err)
	}

	releaseHashes, err := aptrepo.ParseReleaseHashes(releasePayload)
	if err != nil {
		return nil, fmt.Errorf("importer: parsing Release hashes: %w", err)
	}

	data, err := fetchSourcesIndex(cfg, releaseHashes)
	if err != nil {
		return nil, err
	}
	return &sourceIndex{data: data}, nil
}

// highest returns the highest-version stanza for packageName, parsing the whole
// index into a name→best map on first call and reusing it thereafter.
func (idx *sourceIndex) highest(packageName string) (*sourcePackage, error) {
	if idx.byName == nil {
		byName, err := parseAllSourcePackages(idx.data)
		if err != nil {
			return nil, err
		}
		idx.byName = byName
	}
	pkg, ok := idx.byName[packageName]
	if !ok {
		return nil, fmt.Errorf("package %q not found in Sources index", packageName)
	}
	return pkg, nil
}

// fetchSourcesIndex downloads main/source/Sources.gz (using the SHA256 from the
// verified Release hashes as a content-addressed cache key), decompresses it,
// and returns the raw Sources bytes.
func fetchSourcesIndex(cfg ImportConfig, releaseHashes map[string]string) ([]byte, error) {
	l := log.From(cfg.Ctx, log.Importer)

	sourcesPath := "main/source/Sources.gz"
	expectedHash, ok := releaseHashes[sourcesPath]
	if !ok {
		return nil, fmt.Errorf("importer: %s not found in Release file", sourcesPath)
	}

	var sourcesCompressed []byte
	sourcesHash, hashErr := objstore.NewHash(expectedHash)
	if hashErr == nil && cfg.Store.Blobs.Has(sourcesHash) {
		l.Debug("Sources.gz cached (%s)", expectedHash[:12])
		rc, err := cfg.Store.Blobs.Open(sourcesHash)
		if err != nil {
			return nil, fmt.Errorf("importer: reading cached Sources.gz: %w", err)
		}
		sourcesCompressed, err = io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("importer: reading cached Sources.gz: %w", err)
		}
	} else {
		sourcesURL := fmt.Sprintf("%s/dists/%s/%s", cfg.RepoURL, cfg.Dist, sourcesPath)
		l.Info("downloading %s", sourcesURL)
		var err error
		sourcesCompressed, err = httpGet(cfg.HTTPClient, sourcesURL)
		if err != nil {
			return nil, fmt.Errorf("importer: fetching Sources.gz: %w", err)
		}

		actualHash := sha256Hex(sourcesCompressed)
		if actualHash != expectedHash {
			return nil, fmt.Errorf("importer: Sources.gz hash mismatch: got %s, want %s", actualHash, expectedHash)
		}

		if _, err := cfg.Store.Blobs.Store(bytes.NewReader(sourcesCompressed)); err != nil {
			l.Warn("failed to cache Sources.gz: %s", err)
		}
	}

	decompressed, err := stream.GzipDecompress(bytes.NewReader(sourcesCompressed))
	if err != nil {
		return nil, fmt.Errorf("importer: decompressing Sources.gz: %w", err)
	}
	sourcesData, err := io.ReadAll(decompressed)
	decompressed.Close()
	if err != nil {
		return nil, fmt.Errorf("importer: reading decompressed Sources: %w", err)
	}
	return sourcesData, nil
}

// extractInto populates destDir with the package's extracted packaging and
// sources.yml. destDir is the self-contained pkgs/<name> content: the extractors
// and writeSourcesYML write only beneath it.
func extractInto(cfg ImportConfig, srcPkg *sourcePackage, sourceFiles map[string]objstore.Hash, sourceSHA1 map[string]string, destDir string) ([]SourceEntry, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("importer: creating package directory: %w", err)
	}

	if err := extractDebian(cfg, srcPkg, sourceFiles, destDir); err != nil {
		return nil, fmt.Errorf("importer: extracting debian directory: %w", err)
	}

	origEntries := filterOrigEntries(cfg, srcPkg, sourceFiles, sourceSHA1)
	if err := writeSourcesYML(destDir, origEntries); err != nil {
		return nil, fmt.Errorf("importer: writing sources.yml: %w", err)
	}
	return origEntries, nil
}

// extractToTree extracts the package directly into pkgs/<name>/ under the
// working tree (direct, non-git mode).
func extractToTree(cfg ImportConfig, srcPkg *sourcePackage, sourceFiles map[string]objstore.Hash, sourceSHA1 map[string]string) (*ImportResult, error) {
	pkgDir := filepath.Join(cfg.OutputDir, cfg.SubDir, srcPkg.Name)
	origEntries, err := extractInto(cfg, srcPkg, sourceFiles, sourceSHA1, pkgDir)
	if err != nil {
		return nil, err
	}
	return &ImportResult{
		Name:    srcPkg.Name,
		Version: srcPkg.Version,
		Format:  srcPkg.Format,
		Sources: origEntries,
	}, nil
}

// extractAndCommit extracts the package into a throwaway directory and records
// it as an import commit on the package lineage. parent is the previous import
// (nil for a first, orphan import). The commit is built through plumbing; the
// working tree is left untouched for the caller to merge.
func extractAndCommit(cfg ImportConfig, srcPkg *sourcePackage, sourceFiles map[string]objstore.Hash, sourceSHA1 map[string]string, parent *importCommit) (*ImportResult, error) {
	contentDir, err := os.MkdirTemp("", "glbx-import-tree-*")
	if err != nil {
		return nil, fmt.Errorf("importer: creating temp content dir: %w", err)
	}
	defer os.RemoveAll(contentDir)

	origEntries, err := extractInto(cfg, srcPkg, sourceFiles, sourceSHA1, contentDir)
	if err != nil {
		return nil, err
	}

	msg := formatImportMessage(srcPkg.Name, srcPkg.Version, cfg.UpdateTag)
	parentHash := ""
	if parent != nil {
		parentHash = parent.Hash
	}
	commit, err := commitImportTree(cfg.OutputDir, cfg.SubDir, contentDir, srcPkg.Name, msg, parentHash)
	if err != nil {
		return nil, fmt.Errorf("importer: building import commit: %w", err)
	}

	return &ImportResult{
		Name:        srcPkg.Name,
		Version:     srcPkg.Version,
		Format:      srcPkg.Format,
		Sources:     origEntries,
		Committed:   true,
		CommitHash:  commit,
		FirstImport: parent == nil,
	}, nil
}

// sourcePackage holds parsed information about a source package from the Sources index.
type sourcePackage struct {
	Name      string
	Version   string
	Format    string
	Directory string
	Files     []sourceFile
}

// sourceFile represents a single file in a source package's file list.
type sourceFile struct {
	Hash string // SHA-256 hash
	Size string
	Name string
}

// findSourcePackage searches the Sources index data for a package by name.
func findSourcePackage(sourcesData []byte, packageName string) (*sourcePackage, error) {
	reader := deb822.NewReader(bytes.NewReader(sourcesData))

	var best *sourcePackage
	for {
		stanza, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parsing Sources index: %w", err)
		}

		name, ok := stanza["package"]
		if !ok || name != packageName {
			continue
		}

		pkg := &sourcePackage{
			Name:      name,
			Version:   stanza["version"],
			Format:    stanza["format"],
			Directory: stanza["directory"],
		}

		sha256Field, ok := stanza["checksums-sha256"]
		if !ok {
			return nil, fmt.Errorf("package %s missing Checksums-Sha256 field", packageName)
		}

		files, err := parseFileList(sha256Field)
		if err != nil {
			return nil, fmt.Errorf("parsing file list for %s: %w", packageName, err)
		}
		pkg.Files = files

		if best == nil || version.Compare(pkg.Version, best.Version) > 0 {
			best = pkg
		}
	}

	if best == nil {
		return nil, fmt.Errorf("package %q not found in Sources index", packageName)
	}
	return best, nil
}

// parseAllSourcePackages parses every stanza of the Sources index in one pass,
// returning the highest-version stanza for each package name. It is the
// query-many counterpart to findSourcePackage: one parse serves lookups of any
// number of packages against the same index.
func parseAllSourcePackages(sourcesData []byte) (map[string]*sourcePackage, error) {
	reader := deb822.NewReader(bytes.NewReader(sourcesData))

	byName := make(map[string]*sourcePackage)
	for {
		stanza, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parsing Sources index: %w", err)
		}

		name, ok := stanza["package"]
		if !ok {
			continue
		}

		if cur, ok := byName[name]; ok && version.Compare(stanza["version"], cur.Version) <= 0 {
			continue
		}

		sha256Field, ok := stanza["checksums-sha256"]
		if !ok {
			return nil, fmt.Errorf("package %s missing Checksums-Sha256 field", name)
		}
		files, err := parseFileList(sha256Field)
		if err != nil {
			return nil, fmt.Errorf("parsing file list for %s: %w", name, err)
		}

		byName[name] = &sourcePackage{
			Name:      name,
			Version:   stanza["version"],
			Format:    stanza["format"],
			Directory: stanza["directory"],
			Files:     files,
		}
	}
	return byName, nil
}

// parseFileList parses the Checksums-Sha256 field into a list of sourceFiles.
func parseFileList(field string) ([]sourceFile, error) {
	var files []sourceFile
	lines := strings.Split(field, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Format: <hash> <size> <filename>
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		files = append(files, sourceFile{
			Hash: fields[0],
			Size: fields[1],
			Name: fields[2],
		})
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no files found in hash list")
	}
	return files, nil
}

// downloadSourceFiles downloads all source files for a package and stores them
// in the object store. Returns a filename -> objstore.Hash map and a filename
// -> SHA-1 map; the SHA-1 keys the file in the snapshot archive.
func downloadSourceFiles(cfg ImportConfig, pkg *sourcePackage) (map[string]objstore.Hash, map[string]string, error) {
	l := log.From(cfg.Ctx, log.Importer)
	result := make(map[string]objstore.Hash)
	sha1s := make(map[string]string)

	for _, f := range pkg.Files {
		// Check if already in the store
		existing, err := objstore.NewHash(f.Hash)
		if err == nil && cfg.Store.Blobs.Has(existing) {
			l.Debug("cached %s", f.Name)
			sum, err := blobSHA1(cfg.Store, existing)
			if err != nil {
				return nil, nil, fmt.Errorf("hashing cached %s: %w", f.Name, err)
			}
			result[f.Name] = existing
			sha1s[f.Name] = sum
			continue
		}

		fileURL := fmt.Sprintf("%s/%s/%s", cfg.RepoURL, pkg.Directory, f.Name)
		l.Info("downloading %s", fileURL)
		data, err := httpGet(cfg.HTTPClient, fileURL)
		if err != nil {
			return nil, nil, fmt.Errorf("downloading %s: %w", f.Name, err)
		}

		// Verify the downloaded file's hash
		actualHash := sha256Hex(data)
		if actualHash != f.Hash {
			return nil, nil, fmt.Errorf("hash mismatch for %s: got %s, want %s", f.Name, actualHash, f.Hash)
		}

		// Store in object store
		h, err := cfg.Store.Blobs.Store(bytes.NewReader(data))
		if err != nil {
			return nil, nil, fmt.Errorf("storing %s in object store: %w", f.Name, err)
		}

		result[f.Name] = h
		sha1s[f.Name] = stream.SHA1Bytes(data)
	}

	return result, sha1s, nil
}

// blobSHA1 reads a stored blob and returns the hex-encoded SHA-1 of its bytes,
// used to key the file in the snapshot archive when the download was skipped.
func blobSHA1(store *objstore.Store, h objstore.Hash) (string, error) {
	r, err := store.Blobs.Open(h)
	if err != nil {
		return "", err
	}
	defer r.Close()
	return stream.SHA1Reader(r)
}

// filterOrigEntries returns the orig tarball entries for sources.yml, each
// recording the archive URL and the snapshot URL it can be retrieved from.
func filterOrigEntries(cfg ImportConfig, pkg *sourcePackage, files map[string]objstore.Hash, sha1s map[string]string) []SourceEntry {
	var entries []SourceEntry
	for _, f := range pkg.Files {
		if isOrigTarball(f.Name) {
			entries = append(entries, SourceEntry{
				Name: f.Name,
				Hash: files[f.Name],
				URLs: []string{
					fmt.Sprintf("%s/%s/%s", cfg.RepoURL, pkg.Directory, f.Name),
					aptrepo.SnapshotURL(cfg.SnapshotBase, sha1s[f.Name], f.Name),
				},
			})
		}
	}
	return entries
}

// isOrigTarball reports whether a filename is an orig tarball. Detached
// upstream signatures (.asc / .sig) sit next to the orig in some packages
// (e.g. coreutils ships coreutils_*.orig.tar.xz.asc) and must NOT be treated
// as orig tarballs — they are not extractable archives, and including them
// in sources.yml would have the build phase try to bind-mount them as
// component origs.
func isOrigTarball(name string) bool {
	if strings.HasSuffix(name, ".asc") || strings.HasSuffix(name, ".sig") {
		return false
	}
	return strings.Contains(name, ".orig.tar.") || strings.Contains(name, ".orig-")
}

// httpGet fetches a URL and returns its body content.
func httpGet(client *http.Client, url string) ([]byte, error) {
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("HTTP GET %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP GET %s: status %d", url, resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response from %s: %w", url, err)
	}
	return data, nil
}

// sha256Hex computes the SHA-256 hex digest of data.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
