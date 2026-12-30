package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"

	p "github.com/atlas-at/peerpulse/internal/protocol"
)

// ErrOutputs is returned for every output violation: missing, extra, oversize or not a plain file.
var ErrOutputs = errors.New("outputs do not match expected_files")

func violation(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrOutputs}, a...)...)
}

// WriteTask writes work/.peerpulse/task.json and each input under work/.peerpulse/in/, all through
// os.OpenRoot. It never overwrites: an input that already exists is an error.
func WriteTask(l Layout, task map[string]any, inputs []p.File) error {
	root, err := os.OpenRoot(l.Work)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := writeNew(root, ".peerpulse/task.json", p.Indent(task), 0o600); err != nil {
		return err
	}
	for _, f := range inputs {
		if !filepath.IsLocal(f.Path) { // Root allows ".." that lands back inside; inputs must stay under in/
			return fmt.Errorf("input path %q is not local", f.Path)
		}
		name := path.Join(".peerpulse/in", filepath.ToSlash(f.Path))
		if err := root.MkdirAll(path.Dir(name), 0o700); err != nil {
			return err
		}
		if err := writeNew(root, name, f.Data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// WritePipeline writes a pipeline step's delegation record, read-only, to work/.peerpulse/pipeline.json.
func WritePipeline(l Layout, pipeline map[string]any) error {
	root, err := os.OpenRoot(l.Work)
	if err != nil {
		return err
	}
	defer root.Close()
	return writeNew(root, ".peerpulse/pipeline.json", p.Indent(pipeline), 0o400)
}

func writeNew(root *os.Root, name string, data []byte, perm os.FileMode) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Test-only hooks, nil in production. afterLstat runs between an Lstat and the open that follows it,
// afterFstat between the fstat of an opened file and its read.
var afterLstat, afterFstat func(rel string)

const dirBatch = 64

// Collect returns the files the vendor left in work/, in the order of expected, which must hold at
// most p.MaxFiles distinct paths (it comes from p.FileList). The walk goes only toward expected
// paths: the only entries allowed are the top-level .peerpulse folder (skipped), an expected file, and
// a folder that is a strict prefix of an expected path. Any other entry, including an empty folder,
// a symlink or a FIFO, is ErrOutputs at once, which bounds depth, entry count and memory. Hard links
// and a total above maxBytes are violations too. Every failure is ErrOutputs.
func Collect(l Layout, expected []string, maxBytes int64) ([]p.File, error) {
	want := map[string]bool{}
	dirs := map[string]bool{}
	for _, e := range expected {
		if !filepath.IsLocal(filepath.FromSlash(e)) { // also stops the prefix loop below on "/abs"
			return nil, violation("%q is not a local path", e)
		}
		if want[e] {
			return nil, violation("%q is listed twice", e)
		}
		want[e] = true
		for d := path.Dir(e); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	if len(want) > p.MaxFiles {
		return nil, violation("too many expected files")
	}
	// A symlink at work/ itself must not redirect the walk.
	top, err := os.Lstat(l.Work)
	if err != nil || !top.IsDir() {
		return nil, violation("the work folder is not a plain folder")
	}
	if afterLstat != nil {
		afterLstat(".")
	}
	// The trailing "/." makes a FIFO swapped in for work/ fail with ENOTDIR instead of blocking the open.
	// Concatenate: filepath.Join would clean the "." away.
	root, err := os.OpenRoot(l.Work + string(filepath.Separator) + ".")
	if err != nil {
		return nil, violation("%v", err)
	}
	defer root.Close()
	if st, err := root.Stat("."); err != nil || !os.SameFile(top, st) {
		return nil, violation("the work folder changed")
	}
	found := 0
	if err := walk(root, ".", want, dirs, &found); err != nil {
		return nil, err
	}
	if found != len(want) {
		return nil, violation("expected %d files, found %d", len(want), found)
	}
	var out []p.File
	var total int64
	for _, e := range expected {
		data, err := readOne(root, e, maxBytes-total)
		if err != nil {
			return nil, err
		}
		total += int64(len(data))
		sum := sha256.Sum256(data)
		out = append(out, p.File{Path: e, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Data: data})
	}
	return out, nil
}

// openDir opens a folder without blocking (a FIFO swapped in fails O_DIRECTORY) and requires that it
// is the folder `before` described. before is nil only for the root's own ".".
func openDir(root *os.Root, rel string, before os.FileInfo) (*os.File, error) {
	d, err := root.OpenFile(rel, os.O_RDONLY|dirFlags, 0)
	if err != nil {
		return nil, violation("%q: %v", rel, err)
	}
	if before != nil {
		after, err := d.Stat()
		if err != nil || !after.IsDir() || !os.SameFile(before, after) {
			d.Close()
			return nil, violation("%q changed while being read", rel)
		}
	}
	return d, nil
}

// walk lists dir in small batches and stops at the first entry that is not allowed.
func walk(root *os.Root, dir string, want, dirs map[string]bool, found *int) error {
	var before os.FileInfo
	if dir != "." {
		var err error
		if before, err = root.Lstat(dir); err != nil {
			return violation("%v", err)
		}
		if afterLstat != nil {
			afterLstat(dir)
		}
	}
	d, err := openDir(root, dir, before)
	if err != nil {
		return err
	}
	defer d.Close()
	for {
		entries, err := d.ReadDir(dirBatch)
		for _, e := range entries {
			rel := path.Join(dir, e.Name())
			fi, lerr := root.Lstat(rel)
			if lerr != nil {
				return violation("%v", lerr)
			}
			switch {
			case rel == ".peerpulse":
				if !fi.IsDir() {
					return violation(".peerpulse is not a folder")
				}
			case want[rel] && fi.Mode().IsRegular():
				*found++
			case dirs[rel] && fi.IsDir():
				if err := walk(root, rel, want, dirs, found); err != nil {
					return err
				}
			default:
				return violation("%q is not an expected plain file or folder", rel)
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return violation("%v", err)
		}
	}
}

// readOne reads one expected file without following links or blocking, and no more than budget bytes.
func readOne(root *os.Root, name string, budget int64) ([]byte, error) {
	before, err := root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || !singleLink(before) {
		return nil, violation("%q is not a single plain file", name)
	}
	if afterLstat != nil {
		afterLstat(name)
	}
	f, err := root.OpenFile(name, os.O_RDONLY|openFlags, 0)
	if err != nil {
		return nil, violation("%q: %v", name, err)
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) || !singleLink(after) {
		return nil, violation("%q changed while being read", name)
	}
	if after.Size() > budget {
		return nil, violation("outputs exceed the size limit")
	}
	if afterFstat != nil {
		afterFstat(name)
	}
	data, err := io.ReadAll(io.LimitReader(f, budget+1))
	if err != nil || int64(len(data)) > budget {
		return nil, violation("outputs exceed the size limit")
	}
	return data, nil
}
