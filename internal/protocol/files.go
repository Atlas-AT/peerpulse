package protocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// OpenRegular opens a regular file of at most maxBytes, refusing symlinks,
// directories and special files.
func OpenRegular(path string, maxBytes int64) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errf("Expected a regular file, not a symlink, directory or special file.")
	}
	if info.Size() > maxBytes {
		return nil, errf("File exceeds the %d-byte limit.", maxBytes)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|openNoFollow, 0)
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		f.Close()
		return nil, errf("File changed, is not regular, or exceeds the limit.")
	}
	return f, nil
}

// ReadRegular reads a whole regular file of at most maxBytes.
func ReadRegular(path string, maxBytes int64) ([]byte, error) {
	f, err := OpenRegular(path, maxBytes)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, errf("File exceeds the %d-byte limit.", maxBytes)
	}
	return raw, nil
}

func LoadJSON(path string, maxBytes int64) (any, error) {
	raw, err := ReadRegular(path, maxBytes)
	if err != nil {
		return nil, err
	}
	return ParseJSON(raw)
}

// ArtifactPath resolves a relative artifact name under root, refusing any
// symlink along the way.
func ArtifactPath(root, name string) (string, error) {
	here, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if here, err = filepath.Abs(here); err != nil {
		return "", err
	}
	if info, err := os.Stat(here); err != nil || !info.IsDir() {
		return "", errf("Artifact root is not a directory.")
	}
	if _, err := RelativeName(name); err != nil {
		return "", err
	}
	for _, part := range strings.Split(name, "/") {
		here = filepath.Join(here, part)
		if info, err := os.Lstat(here); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", errf("Symlinks are not accepted in receipt artifact paths.")
		}
	}
	return here, nil
}

// MkdirNoSymlink creates each component of rel under root and returns the
// full path. It fails if an existing component is a symlink or not a directory.
// shortcut: check-then-create is not atomic; fine while only this process writes under root.
func MkdirNoSymlink(root, rel string, mode os.FileMode) (string, error) {
	here := root
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." || part == ".." {
			return "", errf("Invalid folder path.")
		}
		here = filepath.Join(here, part)
		info, err := os.Lstat(here)
		if os.IsNotExist(err) {
			if err = os.Mkdir(here, mode); err != nil {
				return "", err
			}
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", errf("%s is a symlink or not a folder; refusing to write through it.", string(Encode(part)))
		}
	}
	return here, nil
}

func DigestFile(path string) (string, int64, error) {
	f, err := OpenRegular(path, MaxFile)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, MaxFile+1))
	if err != nil {
		return "", 0, err
	}
	if n > MaxFile {
		return "", 0, errf("Artifact exceeds the size limit.")
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// ReceiptData builds a receipt for files under root.
func ReceiptData(taskID, root string, files []string) (map[string]any, error) {
	if _, err := IDValue(taskID); err != nil {
		return nil, err
	}
	names, err := FileList(files, MaxArtifacts, false)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, name := range names {
		path, err := ArtifactPath(root, name)
		if err != nil {
			return nil, err
		}
		digest, size, err := DigestFile(path)
		if err != nil {
			return nil, err
		}
		items = append(items, map[string]any{"path": name, "sha256": digest, "size": size})
	}
	return map[string]any{"version": 1, "task_id": taskID, "artifacts": items}, nil
}

// VerifyData checks a receipt against the expected task ID and the files on
// disk under root. It returns the number of files verified.
func VerifyData(data any, taskID, root string, required []string) (int, error) {
	if _, err := IDValue(taskID); err != nil {
		return 0, err
	}
	required, err := FileList(required, MaxArtifacts, true)
	if err != nil {
		return 0, err
	}
	m, ok := data.(map[string]any)
	if !ok || !Keys(m, "version", "task_id", "artifacts") {
		return 0, errf("Invalid receipt fields.")
	}
	if v, ok := IsInt(m["version"]); !ok || v != 1 {
		return 0, errf("Unsupported receipt version.")
	}
	if m["task_id"] != taskID {
		return 0, errf("Receipt task ID does not match the expected task ID.")
	}
	artifacts, ok := m["artifacts"].([]any)
	if !ok || len(artifacts) < 1 || len(artifacts) > MaxArtifacts {
		return 0, errf("Invalid artifacts list.")
	}
	type entry struct {
		path, digest string
		size         int64
	}
	seen := map[string]bool{}
	listed := map[string]bool{}
	var entries []entry
	for _, raw := range artifacts {
		item, ok := raw.(map[string]any)
		if !ok || !Keys(item, "path", "sha256", "size") {
			return 0, errf("Invalid receipt artifact fields.")
		}
		name, err := RelativeName(item["path"])
		if err != nil {
			return 0, err
		}
		if seen[fold.String(name)] {
			return 0, errf("Duplicate artifact paths in receipt.")
		}
		seen[fold.String(name)] = true
		digest, ok := item["sha256"].(string)
		if !ok || !Digest.MatchString(digest) {
			return 0, errf("Invalid SHA-256 digest.")
		}
		size, ok := IsInt(item["size"])
		if !ok || size < 0 || size > MaxFile {
			return 0, errf("Invalid artifact size.")
		}
		listed[name] = true
		entries = append(entries, entry{name, digest, size})
	}
	for _, name := range required {
		if !listed[name] {
			return 0, errf("Receipt does not list required file: %s.", string(Encode(name)))
		}
	}
	for _, e := range entries {
		path, err := ArtifactPath(root, e.path)
		if err != nil {
			return 0, err
		}
		digest, size, err := DigestFile(path)
		if err != nil {
			return 0, err
		}
		if size != e.size || !hmac.Equal([]byte(digest), []byte(e.digest)) {
			return 0, errf("File does not match receipt: %s.", string(Encode(e.path)))
		}
	}
	return len(entries), nil
}

// PrivateWrite creates a new file readable only by its owner. It never
// overwrites.
func PrivateWrite(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// CheckURL accepts a loopback HTTP origin or an HTTPS origin, with no
// credentials, path, query or fragment.
func CheckURL(raw string) (string, error) {
	bad := errf("Use HTTPS for non-loopback relay URLs, without credentials or a path.")
	for _, r := range raw {
		if r <= 32 {
			return "", bad
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" ||
		u.Hostname() == "" || u.Port() == "0" {
		return "", bad
	}
	host := u.Hostname()
	if !(u.Scheme == "https" || (u.Scheme == "http" && (host == "127.0.0.1" || host == "::1"))) {
		return "", bad
	}
	return strings.TrimRight(raw, "/"), nil
}
