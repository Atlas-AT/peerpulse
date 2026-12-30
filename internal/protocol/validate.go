package protocol

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
)

const (
	MaxBody      = 15 * 1024 * 1024
	MaxFiles     = 8
	MaxBytes     = 10 * 1024 * 1024
	MaxFile      = 10 * 1024 * 1024
	MaxTask      = 16 * 1024
	MaxReceipt   = 64 * 1024
	MaxArtifacts = 64
	MaxGroup     = 8
	MaxSteps     = 8 // pipeline steps, the first included
	MaxRounds    = 3
	MaxWait      = 25
	ReceiptName  = ".taskparcel-receipt.json"
)

var (
	RID    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	Token  = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	Group  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	peer   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	ident  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
	Digest = regexp.MustCompile(`^[0-9a-f]{64}$`)
	fold   = cases.Fold()
)

func TokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// GroupID is the same for the same task and recipient set, so resending a group is idempotent.
func GroupID(taskID string, recipients []string) string {
	sorted := append([]string(nil), recipients...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(taskID + "\n" + strings.Join(sorted, ",")))
	return "g-" + hex.EncodeToString(sum[:])[:20]
}

func IDValue(v any) (string, error) {
	s, ok := v.(string)
	if !ok || !ident.MatchString(s) {
		return "", errf("Invalid task ID; use 1-64 letters, digits, dots, underscores or dashes.")
	}
	return s, nil
}

func PeerValue(v any) (string, error) {
	s, ok := v.(string)
	if !ok || !peer.MatchString(s) {
		return "", errf("A single peer is required: 1-32 lowercase letters, digits or dashes.")
	}
	return s, nil
}

// PreviousReceiptName is the input name the relay adds for pipeline steps; senders may not use it.
const PreviousReceiptName = "previous-receipt.json"

var refusedParts = []string{".git", ".peerpulse", ".claude", ".codex", ".agents", ".mcp.json"}

// Reserved reports whether a path is, or sits under, the top-level pipeline-reserved name.
func Reserved(path string) bool {
	return fold.String(strings.SplitN(path, "/", 2)[0]) == PreviousReceiptName
}

func RelativeName(v any) (string, error) {
	s, ok := v.(string)
	if !ok || s == "" || utf8.RuneCountInString(s) > 512 {
		return "", errf("Artifact paths must be nonempty relative paths (max 512 characters).")
	}
	for _, r := range s {
		if r < 32 || r == 127 || r == '\\' || r == ':' {
			return "", errf("Artifact paths may not contain backslashes, colons or control characters.")
		}
	}
	for _, part := range strings.Split(s, "/") {
		if fold.String(part) == ReceiptName {
			return "", errf("That artifact name is reserved for the local receipt.")
		}
		if slices.Contains(refusedParts, fold.String(part)) {
			return "", errf("Artifact paths may not use .git, .peerpulse or vendor config folders.")
		}
	}
	for _, part := range strings.Split(s, "/") {
		if part == "" || part == "." || part == ".." {
			return "", errf("Artifact paths cannot be absolute or contain empty, . or .. components.")
		}
	}
	return s, nil
}

func BoundedText(v any, label string, limit int) (string, error) {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > limit || strings.ContainsRune(s, 0) {
		return "", errf("%s must be nonempty text (max %d characters, no NUL).", label, limit)
	}
	return s, nil
}

// FileList validates a list of relative paths: unique ignoring case, and no
// path that is also a parent folder of another.
func FileList(v any, maximum int, allowEmpty bool) ([]string, error) {
	var items []any
	switch t := v.(type) {
	case []any:
		items = t
	case []string:
		for _, s := range t {
			items = append(items, s)
		}
	default:
		return nil, errf("Expected a list of file paths.")
	}
	if (!allowEmpty && len(items) == 0) || len(items) > maximum {
		return nil, errf("Expected a list of at most %d file paths.", maximum)
	}
	names := make([]string, 0, len(items))
	folded := map[string]bool{}
	for _, item := range items {
		name, err := RelativeName(item)
		if err != nil {
			return nil, err
		}
		names = append(names, name)
		folded[fold.String(name)] = true
	}
	if len(folded) != len(names) {
		return nil, errf("Artifact paths must be unique, including case.")
	}
	for name := range folded {
		parts := strings.Split(name, "/")
		for i := 1; i < len(parts); i++ {
			if folded[strings.Join(parts[:i], "/")] {
				return nil, errf("A file path cannot also be a parent of another file.")
			}
		}
	}
	return names, nil
}

// ValidateTask checks the task contract and returns it unchanged.
func ValidateTask(v any) (map[string]any, error) {
	m, ok := v.(map[string]any)
	keys := []string{"task_id", "scope", "allowed", "not_allowed", "expected_files"}
	if version, present := m["contract_version"]; ok && present {
		if n, isInt := IsInt(version); !isInt || n != 1 {
			return nil, errf("Only contract_version 1 is supported.")
		}
		keys = append(keys, "contract_version")
	}
	if !ok || !Keys(m, keys...) {
		return nil, errf("Task JSON must contain task_id, scope, allowed, not_allowed and expected_files.")
	}
	if _, err := IDValue(m["task_id"]); err != nil {
		return nil, err
	}
	if _, err := BoundedText(m["scope"], "scope", 4000); err != nil {
		return nil, err
	}
	for _, key := range []string{"allowed", "not_allowed"} {
		values, ok := m[key].([]any)
		if !ok || len(values) < 1 || len(values) > 16 {
			return nil, errf("%s must contain 1-16 text entries.", key)
		}
		for _, value := range values {
			if _, err := BoundedText(value, key, 500); err != nil {
				return nil, err
			}
		}
	}
	if _, err := FileList(m["expected_files"], MaxFiles-1, true); err != nil {
		return nil, err
	}
	return m, nil
}

// File is one decoded attachment.
type File struct {
	Path   string
	Size   int64
	SHA256 string
	Data   []byte
}

// CheckFiles validates an attachment list and decodes its bytes.
func CheckFiles(v any) ([]File, error) {
	items, ok := v.([]any)
	if !ok || len(items) > MaxFiles {
		return nil, errf("Invalid attachment list.")
	}
	paths := make([]any, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok || !Keys(m, "path", "size", "sha256", "data") {
			return nil, errf("Invalid attachment fields.")
		}
		paths = append(paths, m["path"])
	}
	if _, err := FileList(paths, MaxFiles, true); err != nil {
		return nil, err
	}
	out := make([]File, 0, len(items))
	total := 0
	for _, item := range items {
		m := item.(map[string]any)
		data, ok1 := m["data"].(string)
		digest, ok2 := m["sha256"].(string)
		if !ok1 || !ok2 {
			return nil, errf("Invalid attachment data.")
		}
		if strings.ContainsAny(data, "\r\n") {
			return nil, errf("Invalid base64 attachment.")
		}
		raw, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return nil, errf("Invalid base64 attachment.")
		}
		total += len(raw)
		if total > MaxBytes {
			return nil, errf("Attachments exceed the 10 MiB combined limit.")
		}
		size, isInt := IsInt(m["size"])
		sum := sha256.Sum256(raw)
		if !isInt || size != int64(len(raw)) || hex.EncodeToString(sum[:]) != digest {
			return nil, errf("Attachment bytes do not match their digest or size.")
		}
		out = append(out, File{Path: m["path"].(string), Size: size, SHA256: digest, Data: raw})
	}
	return out, nil
}

// Metadata lists files without their bytes.
func Metadata(files []File) []any {
	out := make([]any, 0, len(files))
	for _, f := range files {
		out = append(out, map[string]any{"path": f.Path, "size": f.Size, "sha256": f.SHA256})
	}
	return out
}

// Wire returns the attachment in its wire form.
func (f File) Wire() map[string]any {
	return map[string]any{"path": f.Path, "size": f.Size, "sha256": f.SHA256,
		"data": base64.StdEncoding.EncodeToString(f.Data)}
}

// NewFile builds an attachment from bytes.
func NewFile(path string, data []byte) File {
	sum := sha256.Sum256(data)
	return File{Path: path, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Data: data}
}
