package worker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// ErrSnapshot is every refusal or failure to snapshot an owner repository. It never carries git's stderr.
var ErrSnapshot = errors.New("the repository could not be snapshotted")

var errNoGit = errors.New("git was not found at an absolute path")

// gitPath is resolved once, from our own PATH at startup, never from a vendor's.
var gitPath, gitErr = func() (string, error) {
	p, err := exec.LookPath("git")
	if err != nil || !filepath.IsAbs(p) {
		return "", errNoGit
	}
	return p, nil
}()

// hardenedGit is the only way PeerPulse runs git: no system or global config, no fsmonitor, no
// hooks, no transports, no detached maintenance that would outlive the command, and an environment
// of PATH and HOME only. Its stderr is discarded.
func hardenedGit(ctx context.Context, dir string, args ...string) *exec.Cmd {
	full := append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never",
		"-c", "core.attributesFile=/dev/null", "-c", "maintenance.auto=false"}, args...)
	cmd := exec.CommandContext(ctx, gitPath, full...)
	if gitErr != nil {
		cmd.Err = gitErr
	}
	cmd.Dir = dir
	cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1"}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); k == "PATH" || k == "HOME" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	return cmd
}

// Git runs hardenedGit with args and reports only whether it succeeded.
func Git(args ...string) error { return hardenedGit(context.Background(), "", args...).Run() }

var objectID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// Each refusal is ErrSnapshot too; the supervisor turns each into its own fixed note.
var (
	errSnapLink       = fmt.Errorf("%w: a link could leave the snapshot", ErrSnapshot)
	errSnapGitlink    = fmt.Errorf("%w: the tree has a submodule", ErrSnapshot)
	errSnapFilter     = fmt.Errorf("%w: a path has a filter or export-subst attribute", ErrSnapshot)
	errSnapSize       = fmt.Errorf("%w: the tree is too large", ErrSnapshot)
	errSnapGitVersion = fmt.Errorf("%w: git is older than 2.40", ErrSnapshot)
	errSnapName       = fmt.Errorf("%w: a path collides with another or is not plain", ErrSnapshot)
)

const gitTimeout = 5 * time.Minute // for Snapshot+Baseline, and for Patch

// Caps on work/: the snapshot's entries, and what Patch will stage. Variables for tests.
var maxWorkBytes, maxWorkEntries = int64(maxSnapshot), 200_000

// skipped reports a path whose content would become vendor instructions or config the task sender
// did not write: any component named .peerpulse, .claude, .codex or .agents, or a CLAUDE/AGENTS
// instruction file or .mcp.json at any depth. Case is ignored, for case-insensitive file systems.
func skipped(name string) bool {
	parts := strings.Split(name, "/")
	for _, c := range parts {
		for _, s := range []string{".peerpulse", ".claude", ".codex", ".agents"} {
			if strings.EqualFold(c, s) {
				return true
			}
		}
	}
	for _, s := range []string{"CLAUDE.md", "CLAUDE.local.md", "AGENTS.md", "AGENTS.override.md", ".mcp.json"} {
		if strings.EqualFold(parts[len(parts)-1], s) {
			return true
		}
	}
	return false
}

// foldName is the name as a case-insensitive, normalization-insensitive disk (APFS) sees it.
func foldName(name string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFD.String(name)))
}

// localLink reports whether a link at name with target stays inside the snapshot. It holds because
// every parent of name is a real folder the extractor made (so the leading ".." steps walk real
// folders, no more of them than there are parents) and every other link stays inside too. A ".."
// after a name could step back out of a linked folder, so it is refused.
func localLink(name, target string) bool {
	if target == "" || path.IsAbs(target) || strings.ContainsAny(target, "\\:") {
		return false
	}
	up, named := 0, false
	for _, c := range strings.Split(target, "/") {
		switch c {
		case "", ".":
		case "..":
			if named {
				return false
			}
			up++
		default:
			named = true
		}
	}
	return up <= strings.Count(name, "/")
}

// gitVersionOK reports whether `git version` output names git 2.40 or later (check-attr --source).
func gitVersionOK(out string) bool {
	v, ok := strings.CutPrefix(strings.TrimSpace(out), "git version ")
	if !ok {
		return false
	}
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && (major > 2 || major == 2 && minor >= 40)
}

// Snapshot writes the committed tree at repo's HEAD into l.Work and returns that commit. Nothing in
// repo is written, and no hook, filter or fsmonitor runs there. It refuses (ErrSnapshot) gitlinks,
// paths with a filter or export-subst attribute, links that could leave work/, colliding names, and
// more than maxBytes of file content. Vendor config and instruction paths are skipped. Paths the
// owner marked export-ignore are absent too: the owner's own attribute excludes them from archives.
func Snapshot(ctx context.Context, repo string, l Layout, maxBytes int64) (string, error) {
	out, err := hardenedGit(ctx, repo, "version").Output()
	if err != nil {
		return "", ErrSnapshot
	}
	if !gitVersionOK(string(out)) {
		return "", errSnapGitVersion
	}
	out, err = hardenedGit(ctx, repo, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}").Output()
	head := strings.TrimSpace(string(out))
	if err != nil || !objectID.MatchString(head) {
		return "", ErrSnapshot
	}
	// Every command reads the one commit, so a commit made meanwhile cannot slip in between checks.
	tree, err := hardenedGit(ctx, repo, "ls-tree", "-r", "-z", "--full-tree", head).Output()
	if err != nil {
		return "", ErrSnapshot
	}
	var paths bytes.Buffer
	for _, ent := range bytes.Split(tree, []byte{0}) {
		meta, name, ok := bytes.Cut(ent, []byte{'\t'})
		if !ok {
			continue
		}
		if bytes.HasPrefix(meta, []byte("160000 ")) {
			return "", errSnapGitlink
		}
		paths.Write(name)
		paths.WriteByte(0)
	}
	// Archive runs a configured smudge filter and expands export-subst (whose %G? runs gpg) in repo.
	check := hardenedGit(ctx, repo, "check-attr", "-z", "--stdin", "--source="+head, "filter", "export-subst")
	check.Stdin = &paths
	attrs, err := check.Output()
	if err != nil {
		return "", ErrSnapshot
	}
	fields := bytes.Split(attrs, []byte{0})
	for i := 0; i+2 < len(fields); i += 3 {
		if v := string(fields[i+2]); v != "unspecified" && v != "unset" {
			return "", errSnapFilter
		}
	}
	if err := extract(ctx, repo, head, l, maxBytes); err != nil {
		return "", err
	}
	return head, nil
}

func extract(ctx context.Context, repo, head string, l Layout, maxBytes int64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := hardenedGit(ctx, repo, "archive", "--format=tar", head)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ErrSnapshot
	}
	if err := cmd.Start(); err != nil {
		return ErrSnapshot
	}
	root, err := os.OpenRoot(l.Work)
	if err == nil {
		x := extractor{root: root, seen: map[string]bool{}, dirs: map[string]bool{".": true}, budget: maxBytes}
		err = x.untar(stdout)
		root.Close()
	} else {
		err = ErrSnapshot
	}
	if err == nil {
		if _, cerr := io.Copy(io.Discard, stdout); cerr != nil { // the rest of tar's last record
			err = ErrSnapshot
		}
	} else {
		cancel() // a refusal stops git mid-stream
	}
	if werr := cmd.Wait(); err == nil && werr != nil {
		err = ErrSnapshot
	}
	return err
}

// extractor writes tar entries under root. An entry's parent must be a folder it made itself, so no
// entry is ever written through a link, whatever the disk folds together.
type extractor struct {
	root    *os.Root
	seen    map[string]bool // foldName of every entry written
	dirs    map[string]bool // exact names of the folders it made
	budget  int64
	entries int
}

func (x *extractor) untar(r io.Reader) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return ErrSnapshot
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader { // git's commit id comment
			continue
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		if !filepath.IsLocal(filepath.FromSlash(name)) || path.Clean(name) != name || hasGitComponent(name) {
			return errSnapName
		}
		if skipped(name) {
			continue
		}
		if x.entries++; x.entries > maxWorkEntries {
			return errSnapSize
		}
		key := foldName(name)
		if x.seen[key] || !x.dirs[path.Dir(name)] {
			return errSnapName
		}
		x.seen[key] = true
		switch hdr.Typeflag {
		case tar.TypeDir:
			err = x.root.Mkdir(name, 0o700) // fails on anything already there, a link included
			x.dirs[name] = true
		case tar.TypeReg:
			if x.budget -= hdr.Size; hdr.Size < 0 || x.budget < 0 {
				return errSnapSize
			}
			err = writeEntry(x.root, name, hdr.Mode&0o100 != 0, tr)
		case tar.TypeSymlink:
			if !localLink(name, hdr.Linkname) {
				return errSnapLink
			}
			err = x.root.Symlink(hdr.Linkname, name)
		default:
			return errSnapName
		}
		if err != nil {
			return errSnapName
		}
	}
}

func hasGitComponent(name string) bool {
	for _, c := range strings.Split(name, "/") {
		if strings.EqualFold(c, ".git") {
			return true
		}
	}
	return false
}

func writeEntry(root *os.Root, name string, exec bool, r io.Reader) error {
	mode := os.FileMode(0o600)
	if exec {
		mode = 0o700
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// runGit runs git on the run's own repository: l.Git for the history and l.Work as the work tree, so
// a .git the model planted in work/ is never read. It returns stdout only.
func runGit(ctx context.Context, l Layout, args ...string) ([]byte, error) {
	full := append([]string{"--git-dir=" + l.Git, "--work-tree=" + l.Work, "-c", "core.excludesFile=/dev/null",
		"-c", "user.name=PeerPulse", "-c", "user.email=worker@peerpulse.invalid", "-c", "commit.gpgSign=false"}, args...)
	return hardenedGit(ctx, l.Work, full...).Output()
}

// Baseline commits work/ as the snapshot's starting point in l.Git. --force tracks files the owner
// committed although a .gitignore matches them, so edits to them reach the patch.
func Baseline(ctx context.Context, l Layout) error {
	for _, args := range [][]string{
		{"init", "-q", "--template="},
		{"add", "-A", "--force"},
		{"commit", "-q", "--no-verify", "--allow-empty", "-m", "PeerPulse snapshot"},
	} {
		if _, err := runGit(ctx, l, args...); err != nil {
			return ErrSnapshot
		}
	}
	return nil
}

var errPatch = errors.New("the patch could not be made")

// Patch stages everything in work/ and returns the binary diff from the baseline, .peerpulse left
// out, with the changed paths an owner should review first. Tracked files are updated whatever
// .gitignore says. A new file stays out only if the .gitignore files in HEAD ignore it (build
// output): the model's own .gitignore edits and new .gitignore files reach the patch and hide nothing.
func Patch(ctx context.Context, l Layout) ([]byte, []string, error) {
	if checkWork(l.Work) != nil {
		return nil, nil, errPatch
	}
	if _, err := runGit(ctx, l, "add", "-u"); err != nil {
		return nil, nil, errPatch
	}
	if err := addNew(ctx, l); err != nil {
		return nil, nil, errPatch
	}
	raw, err := runGit(ctx, l, "diff", "--cached", "--raw", "-z", "--no-renames", "HEAD", "--", ".", ":!.peerpulse")
	if err != nil {
		return nil, nil, errPatch
	}
	var risky []string
	fields := bytes.Split(raw, []byte{0})
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(string(fields[i])) // ":oldmode newmode oldsha newsha status"
		if len(meta) != 5 {
			return nil, nil, errPatch
		}
		if name := string(fields[i+1]); risk(name, strings.TrimPrefix(meta[0], ":"), meta[1], meta[2] != meta[3]) {
			risky = append(risky, name)
		}
	}
	patch, err := runGit(ctx, l, "diff", "--cached", "--binary", "--no-ext-diff", "--no-textconv", "HEAD", "--", ".", ":!.peerpulse")
	if err != nil {
		return nil, nil, errPatch
	}
	return patch, risky, nil
}

// addNew stages the untracked files of work/ that HEAD's .gitignore files do not ignore, and every
// untracked .gitignore. git decides, in a throwaway view holding HEAD's .gitignore files and an
// empty stand-in for each untracked file, so nested rules and negations mean what they mean in git.
func addNew(ctx context.Context, l Layout) error {
	out, err := runGit(ctx, l, "ls-files", "-z", "--others") // no exclude options: every untracked file
	if err != nil {
		return err
	}
	var all []string
	for _, name := range strings.Split(string(out), "\x00") {
		if name != "" && !strings.HasPrefix(name, ".peerpulse/") {
			all = append(all, name)
		}
	}
	if len(all) == 0 {
		return nil
	}
	dir, err := os.MkdirTemp(l.Root, "ignore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	view, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer view.Close()
	tree, err := runGit(ctx, l, "ls-tree", "-r", "-z", "--full-tree", "HEAD")
	if err != nil {
		return err
	}
	for _, ent := range bytes.Split(tree, []byte{0}) {
		meta, name, ok := strings.Cut(string(ent), "\t")
		f := strings.Fields(meta) // "mode type sha"; git reads no .gitignore through a link
		if !ok || len(f) != 3 || f[1] != "blob" || f[0] == "120000" || path.Base(name) != ".gitignore" {
			continue
		}
		body, err := runGit(ctx, l, "cat-file", "blob", f[2])
		if err != nil {
			return err
		}
		if err := writeView(view, name, body); err != nil {
			return err
		}
	}
	// Keys are folded: on a folding or normalizing disk the view may spell a name as HEAD did. A name
	// that cannot have its stand-in (a HEAD folder of that name) is kept: when unsure, show the file.
	add := map[string]bool{}
	for i, name := range all {
		if i%1024 == 0 && ctx.Err() != nil { // the stand-ins count against gitTimeout too
			return ctx.Err()
		}
		if strings.EqualFold(path.Base(name), ".gitignore") {
			add[foldName(name)] = true
		} else if err := writeView(view, name, nil); errors.Is(err, fs.ErrExist) {
			add[foldName(name)] = true
		} else if err != nil {
			return err
		}
	}
	kept, err := runGit(ctx, Layout{Git: l.Git, Work: dir}, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return err
	}
	for _, name := range strings.Split(string(kept), "\x00") {
		if name != "" {
			add[foldName(name)] = true
		}
	}
	var list bytes.Buffer
	for _, name := range all { // only names git listed in work/ itself
		if add[foldName(name)] {
			list.WriteString(name)
			list.WriteByte(0)
		}
	}
	if list.Len() == 0 {
		return nil
	}
	cmd := hardenedGit(ctx, l.Work, "--literal-pathspecs", "--git-dir="+l.Git, "--work-tree="+l.Work,
		"-c", "core.excludesFile=/dev/null", "add", "--force", "--pathspec-from-file=-", "--pathspec-file-nul")
	cmd.Stdin = &list
	return cmd.Run()
}

// writeView creates name in the ignore view with its parent folders. It refuses a name that is
// already there (fs.ErrExist), such as a folder HEAD had where the model left a file.
func writeView(view *os.Root, name string, body []byte) error {
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return errPatch
	}
	if d := path.Dir(name); d != "." {
		if err := view.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	f, err := view.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// risk reports a change that can run code or instruct a model on the owner's machine once applied:
// a new or retargeted link, a file that became executable, a submodule, vendor instructions or
// config, git attributes or modules, and CI or hook config.
func risk(name, oldMode, newMode string, changed bool) bool {
	base := path.Base(name)
	top, _, nested := strings.Cut(name, "/") // case is ignored, as the owner's file system may
	switch {
	case newMode == "120000" && (oldMode != newMode || changed),
		newMode != oldMode && (newMode == "100755" || newMode == "160000"),
		skipped(name),
		strings.EqualFold(base, ".gitattributes"), strings.EqualFold(base, ".gitmodules"),
		nested && (strings.EqualFold(top, ".github") || strings.EqualFold(top, ".husky")),
		strings.EqualFold(base, ".pre-commit-config.yaml"):
		return true
	}
	return false
}

// checkWork refuses a work/ that is not a real folder, holds a hard-linked file (git, unsandboxed,
// would put a linked outside file's bytes in the patch), holds a nested repository (git would
// record a bare submodule and drop its files), or is over the caps. The top-level .git is not
// walked: git never reads it with --git-dir.
func checkWork(work string) error {
	if fi, err := os.Lstat(work); err != nil || !fi.IsDir() {
		return errPatch
	}
	var total int64
	entries := 0
	return filepath.WalkDir(work, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.EqualFold(d.Name(), ".git") {
			if filepath.Dir(p) != work {
				return errPatch
			}
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil // SkipDir on a file would skip the rest of work/
		}
		if entries++; entries > maxWorkEntries {
			return errPatch
		}
		if d.Type().IsRegular() {
			fi, err := d.Info()
			if err != nil || !singleLink(fi) {
				return errPatch
			}
			if total += fi.Size(); total > maxWorkBytes {
				return errPatch
			}
		}
		return nil
	})
}

// repoNote is a repo worker's done note, kept within the relay's 4000-character limit.
func repoNote(head string, risky []string) string {
	note := noteDone + " HEAD " + head
	if len(risky) == 0 {
		return note
	}
	note += " Review before applying: "
	for i, r := range risky {
		if strings.ContainsFunc(r, unicode.IsControl) || strings.Contains(r, ", ") || !utf8.ValidString(r) {
			r = strconv.Quote(r)
		}
		if i > 0 {
			r = ", " + r
		}
		if len([]rune(note))+len([]rune(r)) > 3900 {
			return note + " and " + strconv.Itoa(len(risky)-i) + " more."
		}
		note += r
	}
	return note
}
