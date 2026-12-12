package plugins

// Building a .bkg package (ADR-016). InstallArchive is the consumer; this is
// the producer. A staging directory holds a manifest.json describing the
// plugin and one directory per payload (the files that payload ships). This
// computes each payload's canonical tree hash, validates the manifest, and
// writes a gzipped tar — manifest.json at the root, each payload tree under its
// declared path — that InstallArchive accepts.
//
// The output is reproducible: given the same staging bytes, the archive is
// byte-identical. Entries are written in a fixed order with zeroed timestamps
// and ownership, so "the same descriptor and commit produce the same package".

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// PackageDir builds a .bkg from a staging directory containing a manifest.json
// and the payload trees it references. It fills each payload's SHA-256 from its
// tree, validates the manifest, and writes the archive. When outPath is empty
// it writes "<name>-<version>.bkg" in the current directory. It returns the
// resolved manifest, the path actually written, and the archive's SHA-256 (hex)
// — the digest a catalog index publishes for the package.
func PackageDir(stagingDir, outPath string) (_ *Manifest, outUsed string, archiveSHA string, _ error) {
	raw, err := os.ReadFile(filepath.Join(stagingDir, "manifest.json")) // #nosec G304 -- caller-provided staging dir
	if err != nil {
		return nil, "", "", fmt.Errorf("staging directory has no manifest.json: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, "", "", fmt.Errorf("staging manifest.json: %w", err)
	}
	if len(m.Payloads) == 0 {
		return nil, "", "", fmt.Errorf("manifest declares no payloads — a .bkg must carry at least one")
	}
	if m.PackagingVersion == 0 {
		m.PackagingVersion = CurrentPackagingVersion
	}
	if outPath == "" {
		outPath = fmt.Sprintf("%s-%s.bkg", m.Name, m.Version)
	}

	// Collect the files to archive, computing each payload's tree hash and
	// checking its entrypoint exists along the way.
	type entry struct {
		name string // slash path inside the archive
		full string // absolute source path
	}
	var files []entry
	for i := range m.Payloads {
		p := &m.Payloads[i]
		cleanPath := filepath.ToSlash(filepath.Clean(p.Path))
		if p.Path == "" || cleanPath != p.Path || strings.HasPrefix(p.Path, "..") || strings.HasPrefix(p.Path, "/") {
			return nil, "", "", fmt.Errorf("payloads[%d].path %q must be a clean relative path", i, p.Path)
		}
		payloadDir := filepath.Join(stagingDir, filepath.FromSlash(p.Path))
		info, statErr := os.Stat(payloadDir)
		if statErr != nil || !info.IsDir() {
			return nil, "", "", fmt.Errorf("payloads[%d]: directory %q not found in staging", i, p.Path)
		}
		if p.Entrypoint == "" {
			return nil, "", "", fmt.Errorf("payloads[%d].entrypoint is required", i)
		}
		entryFile := filepath.Join(payloadDir, filepath.FromSlash(p.Entrypoint))
		if _, statErr := os.Stat(entryFile); statErr != nil {
			return nil, "", "", fmt.Errorf("payloads[%d]: entrypoint %q not found under %q", i, p.Entrypoint, p.Path)
		}
		hash, hashErr := HashPayloadTree(payloadDir)
		if hashErr != nil {
			return nil, "", "", fmt.Errorf("hash payload %q: %w", p.Path, hashErr)
		}
		p.SHA256 = hash

		walkErr := filepath.Walk(payloadDir, func(path string, fi os.FileInfo, err error) error {
			if err != nil || !fi.Mode().IsRegular() {
				return err
			}
			rel, relErr := filepath.Rel(payloadDir, path)
			if relErr != nil {
				return relErr
			}
			files = append(files, entry{name: p.Path + "/" + filepath.ToSlash(rel), full: path})
			return nil
		})
		if walkErr != nil {
			return nil, "", "", walkErr
		}
	}

	// Validate the completed manifest before writing anything.
	if err := m.Validate(); err != nil {
		return nil, "", "", fmt.Errorf("manifest: %w", err)
	}

	manifestJSON, err := json.MarshalIndent(&m, "", "  ")
	if err != nil {
		return nil, "", "", err
	}
	files = append(files, entry{name: "manifest.json"})
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })

	out, err := os.Create(outPath) // #nosec G304 -- caller-chosen output path
	if err != nil {
		return nil, "", "", err
	}
	// Hash the archive bytes as they are written, for the index digest.
	h := sha256.New()
	gz := gzip.NewWriter(io.MultiWriter(out, h))
	tw := tar.NewWriter(gz)

	writeErr := func() error {
		for _, e := range files {
			var content []byte
			if e.name == "manifest.json" {
				content = manifestJSON
			} else {
				b, readErr := os.ReadFile(e.full) // #nosec G304 -- enumerated from the staging tree
				if readErr != nil {
					return readErr
				}
				content = b
			}
			// Zeroed metadata keeps the archive reproducible. Mode bits are
			// not relied on: InstallArchive makes a native entrypoint
			// executable from the runtime class, interpreted runtimes don't
			// need the bit.
			hdr := &tar.Header{
				Name:     e.name,
				Mode:     0o644,
				Size:     int64(len(content)),
				Typeflag: tar.TypeReg,
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if _, err := tw.Write(content); err != nil {
				return err
			}
		}
		return nil
	}()

	// Close writers in order; keep the first error.
	if err := tw.Close(); writeErr == nil {
		writeErr = err
	}
	if err := gz.Close(); writeErr == nil {
		writeErr = err
	}
	if err := out.Close(); writeErr == nil {
		writeErr = err
	}
	if writeErr != nil {
		_ = os.Remove(outPath)
		return nil, "", "", writeErr
	}

	return &m, outPath, hex.EncodeToString(h.Sum(nil)), nil
}
