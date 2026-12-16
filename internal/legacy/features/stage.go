package features

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gardenlinux/glbx/internal/dirhash"
)

// EntryKind is a staged entry's type.
type EntryKind int

const (
	KindDir EntryKind = iota
	KindFile
	KindSymlink
)

// Entry is one staged path: its tree-relative path, kind, executable bit,
// source path on the host, content hash (files) and target (symlinks).
type Entry struct {
	Rel    string
	Kind   EntryKind
	Exec   bool
	Src    string
	Hash   [32]byte
	Target string
}

// StagedTree is the single source of truth for what a sandbox sees: an ordered
// set of entries (relative path → source) including every implied parent
// directory. The same value is hashed into an identity and written into the
// sandbox, so nothing outside it can leak into a phase.
type StagedTree struct {
	entries map[string]*Entry
}

// NewStagedTree collects the given roots (paths relative to base, slash
// separated) and, for directories, their whole subtrees. Symlinks are taken as
// symlinks and never followed; parents of every root are implied directories.
// A root that does not exist is skipped (nullglob semantics); a special file
// is an error.
func NewStagedTree(base string, roots []string) (*StagedTree, error) {
	s := &StagedTree{entries: make(map[string]*Entry)}
	for _, root := range roots {
		if err := s.add(base, root); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *StagedTree) add(base, rel string) error {
	rel = strings.Trim(filepath.ToSlash(filepath.Clean(rel)), "/")
	if rel == "." {
		rel = ""
	}
	if strings.HasPrefix(rel, "../") || rel == ".." {
		return fmt.Errorf("staged path %q escapes %s", rel, base)
	}
	src := filepath.Join(base, filepath.FromSlash(rel))
	info, err := os.Lstat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	// Implied parents.
	if rel != "" {
		parts := strings.Split(rel, "/")
		for i := 1; i < len(parts); i++ {
			p := strings.Join(parts[:i], "/")
			if _, ok := s.entries[p]; !ok {
				s.entries[p] = &Entry{Rel: p, Kind: KindDir, Src: filepath.Join(base, filepath.FromSlash(p))}
			}
		}
	}
	return s.addPath(base, rel, src, info)
}

func (s *StagedTree) addPath(base, rel, src string, info os.FileInfo) error {
	mode := info.Mode()
	switch {
	case mode&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		s.entries[rel] = &Entry{Rel: rel, Kind: KindSymlink, Src: src, Target: target}
	case mode.IsDir():
		if rel != "" {
			s.entries[rel] = &Entry{Rel: rel, Kind: KindDir, Src: src}
		}
		ents, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range ents {
			childRel := e.Name()
			if rel != "" {
				childRel = rel + "/" + e.Name()
			}
			ci, err := os.Lstat(filepath.Join(src, e.Name()))
			if err != nil {
				return err
			}
			if err := s.addPath(base, childRel, filepath.Join(src, e.Name()), ci); err != nil {
				return err
			}
		}
	case mode.IsRegular():
		h, err := hashFileContent(src)
		if err != nil {
			return err
		}
		s.entries[rel] = &Entry{Rel: rel, Kind: KindFile, Exec: mode&0100 != 0, Src: src, Hash: h}
	default:
		return fmt.Errorf("staged path %s is not a regular file, directory or symlink", src)
	}
	return nil
}

func hashFileContent(p string) ([32]byte, error) {
	var out [32]byte
	f, err := os.Open(p)
	if err != nil {
		return out, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return out, err
	}
	copy(out[:], h.Sum(nil))
	return out, nil
}

// DropFiles removes every non-directory entry whose base name matches
// pattern (path.Match syntax), so it is neither hashed nor staged.
func (s *StagedTree) DropFiles(pattern string) {
	for rel, e := range s.entries {
		if e.Kind == KindDir {
			continue
		}
		if ok, _ := path.Match(pattern, base(rel)); ok {
			delete(s.entries, rel)
		}
	}
}

// Entries returns every entry in path order (parents before children).
func (s *StagedTree) Entries() []*Entry {
	out := make([]*Entry, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out
}

// Paths returns every entry's relative path, in order. Directories carry a
// trailing slash, symlinks " -> target".
func (s *StagedTree) Paths() []string {
	var out []string
	for _, e := range s.Entries() {
		switch e.Kind {
		case KindDir:
			out = append(out, e.Rel+"/")
		case KindSymlink:
			out = append(out, e.Rel+" -> "+e.Target)
		default:
			out = append(out, e.Rel)
		}
	}
	return out
}

// Entry returns the staged entry at rel, or nil.
func (s *StagedTree) Entry(rel string) *Entry { return s.entries[rel] }

// Has reports whether rel is staged.
func (s *StagedTree) Has(rel string) bool {
	_, ok := s.entries[rel]
	return ok
}

// Hash is the dirhash of the tree the entries form: exactly what
// dirhash.HashDirectory returns for a directory holding the staged tree.
func (s *StagedTree) Hash() string {
	children := make(map[string][]*Entry)
	for _, e := range s.entries {
		parent := ""
		if i := strings.LastIndexByte(e.Rel, '/'); i >= 0 {
			parent = e.Rel[:i]
		}
		children[parent] = append(children[parent], e)
	}
	var hashDir func(dir string) []byte
	hashDir = func(dir string) []byte {
		kids := children[dir]
		sort.Slice(kids, func(i, j int) bool { return base(kids[i].Rel) < base(kids[j].Rel) })
		h := sha256.New()
		for _, e := range kids {
			var typ byte
			var content []byte
			switch e.Kind {
			case KindDir:
				typ = dirhash.TypeDirectory
				content = hashDir(e.Rel)
			case KindSymlink:
				typ = dirhash.TypeSymlink
				d := sha256.Sum256([]byte(e.Target))
				content = d[:]
			default:
				typ = dirhash.TypeRegular
				if e.Exec {
					typ = dirhash.TypeExecutable
				}
				content = e.Hash[:]
			}
			h.Write([]byte{typ})
			nd := sha256.Sum256([]byte(base(e.Rel)))
			h.Write(nd[:])
			h.Write(content)
		}
		return h.Sum(nil)
	}
	return hex.EncodeToString(hashDir(""))
}

func base(rel string) string {
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		return rel[i+1:]
	}
	return rel
}

// WriteTar streams the tree as a deterministic tar (owner 0:0, mode 0755 for
// directories and executables, 0644 otherwise, every mtime pinned), suitable
// for `tar -x` inside a sandbox. Each file's content is re-hashed while it is
// written; a file that changed since the tree was hashed fails the write, so
// what is staged is exactly what was hashed.
func (s *StagedTree) WriteTar(w io.Writer, mtime int64) error {
	tw := tar.NewWriter(w)
	mt := time.Unix(mtime, 0).UTC()
	for _, e := range s.Entries() {
		hdr := &tar.Header{
			Name:    e.Rel,
			ModTime: mt,
			Uid:     0,
			Gid:     0,
			Format:  tar.FormatPAX,
		}
		switch e.Kind {
		case KindDir:
			hdr.Typeflag = tar.TypeDir
			hdr.Name += "/"
			hdr.Mode = 0755
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
		case KindSymlink:
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = e.Target
			hdr.Mode = 0777
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
		default:
			f, err := os.Open(e.Src)
			if err != nil {
				return err
			}
			fi, err := f.Stat()
			if err != nil {
				f.Close()
				return err
			}
			hdr.Typeflag = tar.TypeReg
			hdr.Mode = 0644
			if e.Exec {
				hdr.Mode = 0755
			}
			hdr.Size = fi.Size()
			if err := tw.WriteHeader(hdr); err != nil {
				f.Close()
				return err
			}
			h := sha256.New()
			_, err = io.Copy(tw, io.TeeReader(io.LimitReader(f, fi.Size()), h))
			f.Close()
			if err != nil {
				return fmt.Errorf("stage %s: %w", e.Rel, err)
			}
			var got [32]byte
			copy(got[:], h.Sum(nil))
			if got != e.Hash {
				return fmt.Errorf("stage %s: content changed since it was hashed", e.Rel)
			}
		}
	}
	return tw.Close()
}

// StageSet returns the staged tree of phase for resolution r: for every
// resolved feature, the builder-contract files of that phase, plus the files
// the resolved features' builder.requires name for it. Paths are relative to
// the feature dir root (i.e. "<feature>/<file>"), so the tree is mounted as
// /builder/features. Unrelated features are never staged.
func StageSet(phase Phase, t *Tree, r *Resolution) (*StagedTree, error) {
	if _, ok := contractPatterns[phase]; !ok {
		return nil, fmt.Errorf("unknown phase %q", phase)
	}
	roots, err := t.contractPaths(phase, r)
	if err != nil {
		return nil, err
	}
	req, err := t.requiredPaths(phase, r)
	if err != nil {
		return nil, err
	}
	roots = append(roots, req...)
	st, err := NewStagedTree(t.Dir, roots)
	if err != nil {
		return nil, err
	}
	// Every resolved feature has its directory, even if it stages nothing for
	// this phase, so `[ -e /builder/features/<f>/x ]` probes behave.
	for _, f := range r.Features {
		if !st.Has(f) {
			st.entries[f] = &Entry{Rel: f, Kind: KindDir, Src: t.Path(f)}
		}
	}
	return st, nil
}
