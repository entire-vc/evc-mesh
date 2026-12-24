package privateadmission

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strings"

	"github.com/entire-vc/evc-mesh/internal/extensions"
	"github.com/entire-vc/evc-mesh/internal/extensions/repoinstall"
)

const (
	MaxArchiveBytes  = 64 << 20
	MaxReceiptBytes  = 1 << 20
	maxUnpackedBytes = 128 << 20
	maxManifestBytes = 1 << 20
	manifestFileName = "mesh-extension.json"
)

// VerifySourceArchive hashes the real archive bytes (never trusting artifact
// metadata checksum), safely extracts mesh-extension.json without writing to
// disk, validates the manifest schema/version/compatibility, and rejects any
// unconsented capability additions relative to the currently installed row.
func VerifySourceArchive(archiveBytes []byte, expectedSHA256, expectedExtID, expectedVersion string, currentManifestRaw json.RawMessage) (json.RawMessage, string, error) {
	if len(archiveBytes) == 0 {
		return nil, "", PinMismatch("private source archive is empty")
	}
	sum := sha256.Sum256(archiveBytes)
	actualSHA := hex.EncodeToString(sum[:])
	if actualSHA != expectedSHA256 {
		return nil, "", PinMismatch("private source archive sha256 mismatch")
	}

	rawManifest, err := extractManifestFromTarGz(archiveBytes)
	if err != nil {
		return nil, "", PinMismatch("private source archive manifest invalid: %v", err)
	}
	m, err := repoinstall.ValidateManifest(rawManifest)
	if err != nil {
		return nil, "", PinMismatch("private source archive manifest failed validation: %v", err)
	}
	if m.ID != expectedExtID || m.Version != expectedVersion {
		return nil, "", PinMismatch("archive manifest says %s@%s, expected %s@%s", m.ID, m.Version, expectedExtID, expectedVersion)
	}
	if !repoinstall.MeshAPICompatibleHere(m.MeshAPI) {
		return nil, "", PinMismatch("archive manifest mesh_api %q is incompatible with this Mesh API", m.MeshAPI)
	}
	if len(currentManifestRaw) > 0 {
		cur, perr := extensions.ParseManifest(currentManifestRaw)
		if perr != nil {
			return nil, "", PinMismatch("current installed manifest is unreadable: %v", perr)
		}
		if added := repoinstall.NewCapabilities(repoinstall.Capabilities(cur), repoinstall.Capabilities(m)); len(added) > 0 {
			return nil, "", PinMismatch("private source archive adds unconsented capabilities: %v", added)
		}
	}

	mSum := sha256.Sum256(m.Raw)
	return m.Raw, hex.EncodeToString(mSum[:]), nil
}

// extractManifestFromTarGz finds mesh-extension.json either at the archive root
// ("mesh-extension.json") or inside a single top-level directory
// ("<prefix>/mesh-extension.json", standard for git archive tarballs). Any path
// traversal, symlink manifest, or duplicate manifest fails closed.
func extractManifestFromTarGz(archiveBytes []byte) (json.RawMessage, error) {
	zr, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		return nil, errors.New("not a valid gzip archive")
	}
	defer func() { _ = zr.Close() }()

	tr := tar.NewReader(io.LimitReader(zr, maxUnpackedBytes))
	var found []byte
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		rawName := strings.TrimPrefix(h.Name, "./")
		if strings.HasPrefix(rawName, "/") || strings.Contains(rawName, "..") {
			return nil, errors.New("archive contains unsafe path")
		}
		cleaned := path.Clean(rawName)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return nil, errors.New("archive contains unsafe path")
		}
		isRootManifest := cleaned == manifestFileName
		isSingleDirManifest := false
		if !isRootManifest && strings.HasSuffix(cleaned, "/"+manifestFileName) {
			parts := strings.Split(cleaned, "/")
			if len(parts) == 2 && parts[0] != "" && parts[0] != "." && parts[0] != ".." {
				isSingleDirManifest = true
			}
		}
		if !isRootManifest && !isSingleDirManifest {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return nil, errors.New("mesh-extension.json must be a regular file")
		}
		if found != nil {
			return nil, errors.New("archive contains multiple mesh-extension.json entries")
		}
		b, rerr := io.ReadAll(io.LimitReader(tr, maxManifestBytes+1))
		if rerr != nil || len(b) > maxManifestBytes {
			return nil, errors.New("mesh-extension.json is unreadable or too large")
		}
		found = b
	}
	if found == nil {
		return nil, errors.New("archive does not contain mesh-extension.json")
	}
	return found, nil
}
