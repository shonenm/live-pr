// Package git wraps the handful of git commands live-pr needs by shelling out,
// rather than pulling in a full git library.
package git

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shonenm/live-pr/v2/internal/debugtime"
)

func run(args ...string) (string, error) {
	if done := debugtime.Start("git " + args[0]); done != nil {
		defer done()
	}
	cmd := exec.Command("git", args...)
	// live-pr reads in the background while agents commit in the same
	// checkout: never take index.lock just to refresh the stat cache.
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, detail)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// RepoRoot returns the absolute path to the current repository's top level.
func RepoRoot() (string, error) {
	return run("rev-parse", "--show-toplevel")
}

// CommonDir returns the absolute path of the repository's common .git
// directory for the checkout at dir. Linked worktrees share it with their
// main checkout, so it identifies the repository across worktrees.
func CommonDir(dir string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--git-common-dir")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return "", fmt.Errorf("git rev-parse --git-common-dir: %w: %s", err, detail)
		}
		return "", fmt.Errorf("git rev-parse --git-common-dir: %w", err)
	}
	path := strings.TrimSpace(string(out))
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve git common dir: %w", err)
	}
	path = filepath.Clean(path)
	// Git may return a real path (/private/var/...) for a linked worktree
	// even when the caller used its filesystem alias (/var/...). Express the
	// common dir in the caller's namespace so repository state keeps its
	// historical main-checkout identity.
	dirAbs, absErr := filepath.Abs(dir)
	dirReal, dirErr := filepath.EvalSymlinks(dirAbs)
	pathReal, pathErr := filepath.EvalSymlinks(path)
	if absErr == nil && dirErr == nil && pathErr == nil {
		if rel, relErr := filepath.Rel(dirReal, pathReal); relErr == nil {
			candidate := filepath.Clean(filepath.Join(dirAbs, rel))
			if resolved, resolveErr := filepath.EvalSymlinks(candidate); resolveErr == nil && resolved == pathReal {
				return candidate, nil
			}
		}
	}
	return path, nil
}

// CurrentBranch returns the checked-out branch name (e.g. "main", "feature/x").
func CurrentBranch() (string, error) {
	return run("rev-parse", "--abbrev-ref", "HEAD")
}

// Revision resolves rev to its full object ID.
func Revision(rev string) (string, error) { return run("rev-parse", "--verify", rev+"^{commit}") }

// RevisionTree resolves rev to the ID of its tree.
func RevisionTree(rev string) (string, error) { return run("rev-parse", "--verify", rev+"^{tree}") }

// RevisionRelation describes local relative to a published revision.
type RevisionRelation uint8

const (
	RevisionUnknown RevisionRelation = iota
	RevisionSynced
	RevisionLocalAhead
	RevisionRemoteAhead
	RevisionDiverged
)

// CompareRevisions classifies local relative to remote by graph reachability.
// RevisionDistance returns commits unique to local and remote.
func RevisionDistance(local, remote string) (ahead, behind int, err error) {
	out, err := run("rev-list", "--left-right", "--count", local+"..."+remote)
	if err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Sscan(out, &ahead, &behind); err != nil {
		return 0, 0, fmt.Errorf("parse revision distance %q: %w", out, err)
	}
	return ahead, behind, nil
}

func CompareRevisions(local, remote string) (RevisionRelation, error) {
	localOID, err := Revision(local)
	if err != nil {
		return RevisionUnknown, err
	}
	remoteOID, err := Revision(remote)
	if err != nil {
		return RevisionUnknown, err
	}
	if localOID == remoteOID {
		return RevisionSynced, nil
	}
	remoteIsAncestor, err := IsAncestor(remoteOID, localOID)
	if err != nil {
		return RevisionUnknown, err
	}
	if remoteIsAncestor {
		return RevisionLocalAhead, nil
	}
	localIsAncestor, err := IsAncestor(localOID, remoteOID)
	if err != nil {
		return RevisionUnknown, err
	}
	if localIsAncestor {
		return RevisionRemoteAhead, nil
	}
	return RevisionDiverged, nil
}

// IsAncestor reports whether ancestor is reachable from descendant.
func IsAncestor(ancestor, descendant string) (bool, error) {
	cmd := exec.Command("git", "merge-base", "--is-ancestor", "--end-of-options", ancestor, descendant)
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("git merge-base --is-ancestor %s %s: %w", ancestor, descendant, err)
	}
	return true, nil
}

// ExistingCommits checks which commit OIDs are present in the local object
// database using one git cat-file --batch-check invocation. Non-OID strings
// are ignored.
func ExistingCommits(oids []string) (map[string]bool, error) {
	candidates := make([]string, 0, len(oids))
	seen := make(map[string]bool, len(oids))
	for _, oid := range oids {
		if !looksLikeOID(oid) || seen[oid] {
			continue
		}
		seen[oid] = true
		candidates = append(candidates, oid)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if done := debugtime.Start("git cat-file commits"); done != nil {
		defer done()
	}
	cmd := exec.Command("git", "cat-file", "--batch-check=%(objectname) %(objecttype)")
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	var stdin, stderr bytes.Buffer
	for _, oid := range candidates {
		stdin.WriteString(oid)
		stdin.WriteByte('\n')
	}
	cmd.Stdin = &stdin
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("git cat-file --batch-check: %w: %s", err, detail)
		}
		return nil, fmt.Errorf("git cat-file --batch-check: %w", err)
	}
	existing := make(map[string]bool, len(candidates))
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for i := 0; i < len(candidates) && scanner.Scan(); i++ {
		if strings.HasSuffix(scanner.Text(), " commit") {
			existing[candidates[i]] = true
		}
	}
	return existing, nil
}

// CommitAncestors returns commit OIDs reachable from rev and not from any
// commit in excludes, in reverse topological order (descendants before
// ancestors), capped at maxCount. Every rev and exclude must resolve locally.
func CommitAncestors(rev string, excludes []string, maxCount int) ([]string, error) {
	if rev == "" || maxCount <= 0 {
		return nil, nil
	}
	args := []string{"rev-list", "--topo-order", fmt.Sprintf("--max-count=%d", maxCount), "--end-of-options", rev}
	for _, ex := range excludes {
		if ex != "" {
			args = append(args, "^"+ex)
		}
	}
	out, err := run(args...)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// Push pushes the branch to origin, setting upstream. A stalled SSH/HTTPS
// transport must not hang the caller forever, so the push is bounded; the
// limit is longer than FetchPull's because a push carries data up.
func Push(branch string) error { return push(branch, false) }

// PushNoPrompt is Push for callers that own the terminal, such as the TUI:
// a missing credential fails the push instead of prompting on the tty.
func PushNoPrompt(branch string) error { return push(branch, true) }

// noPrompt stops a network git command from asking for credentials, a key
// passphrase or host-key confirmation on the controlling terminal, where the
// prompt would draw over the TUI and compete with it for keystrokes.
func noPrompt(cmd *exec.Cmd) {
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	detachTerminal(cmd)
}

func push(branch string, quiet bool) error {
	if done := debugtime.Start("git push"); done != nil {
		defer done()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "push", "-u", "origin", branch)
	if quiet {
		noPrompt(cmd)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if _, err := cmd.Output(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return fmt.Errorf("git push -u origin %s: %w: %s", branch, err, detail)
		}
		return fmt.Errorf("git push -u origin %s: %w", branch, err)
	}
	return nil
}

// DefaultBase returns the branch to compare against: the remote's default
// (origin/HEAD, e.g. "origin/main") when known, else a local main/master,
// falling back to "main".
func DefaultBase() string {
	if out, err := run("symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil && out != "" {
		return out
	}
	for _, b := range []string{"main", "master"} {
		if _, err := run("rev-parse", "--verify", "--quiet", "refs/heads/"+b); err == nil {
			return b
		}
	}
	// A custom-default clone may lack origin/HEAD. Use the sole local branch
	// proven to be an ancestor of the checkout; ambiguity still falls back.
	current, _ := CurrentBranch()
	if refs, err := run("for-each-ref", "--format=%(refname:short)", "refs/heads"); err == nil {
		candidate := ""
		for _, ref := range strings.Split(refs, "\n") {
			if ref == "" || ref == current {
				continue
			}
			ancestor, err := IsAncestor(ref, "HEAD")
			if err != nil || !ancestor {
				continue
			}
			if candidate != "" {
				candidate = ""
				break
			}
			candidate = ref
		}
		if candidate != "" {
			return candidate
		}
	}
	return "main"
}

// ResolveBase turns a GitHub base name into the freshest local Git revision,
// preferring its origin remote-tracking ref when available.
func ResolveBase(base string) string {
	if base == "" {
		return DefaultBase()
	}
	if strings.HasPrefix(base, "origin/") {
		return base
	}
	if _, err := run("rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+base); err == nil {
		return "origin/" + base
	}
	return base
}

// MergeBase returns the best common ancestor of two revisions.
func MergeBase(base, head string) (string, error) {
	out, err := run("merge-base", "--end-of-options", base, head)
	if err != nil {
		return "", fmt.Errorf("git merge-base %s %s: %w", base, head, err)
	}
	return out, nil
}

// Commit is a git commit reduced to what the timeline needs.
type Commit struct {
	SHA     string
	Date    string // "2006-01-02T15:04"
	Subject string
	Body    string
}

// Commits returns the commits in base..HEAD, oldest first.
func Commits(base string) ([]Commit, error) { return CommitsRange(base, "HEAD") }

// CommitsRange returns commits in base..head, oldest first.
func CommitsRange(base, head string) ([]Commit, error) {
	// \x1f separates fields, \x1e separates records (so bodies may contain \n).
	out, err := run("log", "--reverse",
		"--date=format:%Y-%m-%dT%H:%M",
		"--format=%h%x1f%ad%x1f%s%x1f%b%x1e",
		"--end-of-options", base+".."+head)
	if err != nil {
		return nil, err
	}
	var commits []Commit
	for _, rec := range strings.Split(out, "\x1e") {
		rec = strings.Trim(rec, "\n")
		if rec == "" {
			continue
		}
		f := strings.SplitN(rec, "\x1f", 4)
		if len(f) < 3 {
			continue
		}
		c := Commit{SHA: f[0], Date: f[1], Subject: f[2]}
		if len(f) == 4 {
			c.Body = strings.TrimSpace(f[3])
		}
		commits = append(commits, c)
	}
	return commits, nil
}

// ChangeStats summarizes a diff range for PR list metadata.
type ChangeStats struct {
	Files, Additions, Deletions int
}

// MergeReadiness describes how far head trails base and which paths conflict.
type MergeReadiness struct {
	Behind        int
	ConflictFiles []string
}

// CheckMergeReadiness simulates merging head into base without touching HEAD,
// the index, or the worktree.
func CheckMergeReadiness(base, head string) (MergeReadiness, error) {
	behindText, err := run("rev-list", "--count", "--end-of-options", head+".."+base)
	if err != nil {
		return MergeReadiness{}, err
	}
	var readiness MergeReadiness
	if _, err := fmt.Sscan(behindText, &readiness.Behind); err != nil {
		return MergeReadiness{}, fmt.Errorf("parse commits behind %q: %w", behindText, err)
	}
	cmd := exec.Command("git", "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", "--end-of-options", base, head)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, mergeErr := cmd.Output()
	if mergeErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(mergeErr, &exitErr) {
			detail := strings.TrimSpace(stderr.String())
			if detail != "" {
				return MergeReadiness{}, fmt.Errorf("git merge-tree %s %s: %w: %s", base, head, mergeErr, detail)
			}
			return MergeReadiness{}, fmt.Errorf("git merge-tree %s %s: %w", base, head, mergeErr)
		}
		readiness.ConflictFiles = parseMergeTreeConflicts(out)
		if len(readiness.ConflictFiles) == 0 {
			readiness.ConflictFiles = parseMergeTreeConflicts(stderr.Bytes())
		}
	}
	if len(readiness.ConflictFiles) > 0 {
		return readiness, nil
	}
	extra, err := contentConflicts(base, head)
	if err != nil {
		return readiness, err
	}
	readiness.ConflictFiles = extra
	return readiness, nil
}

func parseMergeTreeConflicts(out []byte) []string {
	var files []string
	seen := map[string]bool{}
	for i, part := range bytes.Split(out, []byte{0}) {
		path := strings.TrimSpace(string(part))
		if path == "" || seen[path] || i == 0 && looksLikeOID(path) {
			continue
		}
		seen[path] = true
		files = append(files, path)
	}
	return files
}

const (
	maxContentConflictFiles = 32
	maxContentConflictBlob  = 1 << 20
)

func contentConflicts(base, head string) ([]string, error) {
	mergeBase, err := MergeBase(base, head)
	if err != nil {
		return nil, err
	}
	baseFiles, err := changedPaths(mergeBase, base)
	if err != nil {
		return nil, err
	}
	headFiles, err := changedPaths(mergeBase, head)
	if err != nil {
		return nil, err
	}
	overlap := make([]string, 0, min(len(baseFiles), len(headFiles)))
	for path := range baseFiles {
		if _, ok := headFiles[path]; ok {
			overlap = append(overlap, path)
		}
	}
	sort.Strings(overlap)
	if len(overlap) > maxContentConflictFiles {
		overlap = overlap[:maxContentConflictFiles]
	}
	dir, err := os.MkdirTemp("", "live-pr-merge-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	var blobs blobReader
	defer blobs.close()
	var files []string
	for _, path := range overlap {
		ours, theirs, ancestor := headFiles[path].after, baseFiles[path].after, headFiles[path].before
		if ours == "" || theirs == "" {
			// The path changed on both sides but is absent on one: a
			// modify/delete overlap, which is a conflict. (Absent on both
			// is delete/delete, which is not.)
			if ours != theirs {
				files = append(files, path)
			}
			continue
		}
		if ours == theirs || ours == ancestor || theirs == ancestor {
			// Both sides hold the same content, or one side left the
			// content alone (a mode change): nothing to merge.
			continue
		}
		oursData, err := blobs.read(ours)
		if err != nil {
			return nil, err
		}
		theirsData, err := blobs.read(theirs)
		if err != nil {
			return nil, err
		}
		if len(oursData) > maxContentConflictBlob || len(theirsData) > maxContentConflictBlob {
			continue
		}
		var ancestorData []byte
		if ancestor != "" {
			if ancestorData, err = blobs.read(ancestor); err != nil {
				return nil, err
			}
		}
		oursPath := filepath.Join(dir, "ours")
		basePath := filepath.Join(dir, "base")
		theirsPath := filepath.Join(dir, "theirs")
		if err := os.WriteFile(oursPath, oursData, 0o600); err != nil {
			return nil, err
		}
		if err := os.WriteFile(basePath, ancestorData, 0o600); err != nil {
			return nil, err
		}
		if err := os.WriteFile(theirsPath, theirsData, 0o600); err != nil {
			return nil, err
		}
		cmd := exec.Command("git", "merge-file", "--quiet", oursPath, basePath, theirsPath)
		if err := cmd.Run(); err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() > 0 {
				files = append(files, path)
				continue
			}
		}
	}
	return files, nil
}

// pathChange holds the blob IDs of one changed path on either end of a diff.
// An empty ID means there is no file content there: the path is absent, or
// it is a submodule.
type pathChange struct {
	before, after string
}

func changedPaths(from, to string) (map[string]pathChange, error) {
	out, err := run("diff", "--raw", "--no-abbrev", "-z", from, to)
	if err != nil {
		return nil, err
	}
	paths := map[string]pathChange{}
	fields := strings.Split(out, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		// ":<old mode> <new mode> <old id> <new id> <status>", then the path.
		meta := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(meta) != 5 {
			return nil, fmt.Errorf("git diff --raw %s %s: unexpected record %q", from, to, fields[i])
		}
		change := pathChange{before: blobID(meta[0], meta[2]), after: blobID(meta[1], meta[3])}
		path := fields[i+1]
		if meta[4][0] == 'R' || meta[4][0] == 'C' {
			// A rename or copy names its source first; the "before" ID
			// belongs to that source, and the destination did not exist.
			if i+2 >= len(fields) {
				return nil, fmt.Errorf("git diff --raw %s %s: truncated record %q", from, to, fields[i])
			}
			i++
			path = fields[i+1]
			change.before = ""
		}
		paths[path] = change
	}
	return paths, nil
}

// blobID returns id when a diff side holds file content, and "" when the
// path is absent there (all-zero ID) or is a submodule.
func blobID(mode, id string) string {
	if mode == "160000" || strings.Trim(id, "0") == "" {
		return ""
	}
	return id
}

// blobReader reads blobs through one `git cat-file --batch` process, started
// on first use.
type blobReader struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *bufio.Reader
}

func (r *blobReader) read(id string) ([]byte, error) {
	if r.cmd == nil {
		cmd := exec.Command("git", "cat-file", "--batch")
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("git cat-file --batch: %w", err)
		}
		r.cmd, r.stdin, r.out = cmd, stdin, bufio.NewReader(stdout)
	}
	if _, err := io.WriteString(r.stdin, id+"\n"); err != nil {
		return nil, fmt.Errorf("git cat-file --batch: %w", err)
	}
	// "<id> <type> <size>", the contents, then a newline.
	header, err := r.out.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("git cat-file --batch %s: %w", id, err)
	}
	var gotID, kind string
	var size int
	if _, err := fmt.Sscan(header, &gotID, &kind, &size); err != nil {
		return nil, fmt.Errorf("git cat-file --batch %s: unexpected reply %q", id, strings.TrimSpace(header))
	}
	data := make([]byte, size+1)
	if _, err := io.ReadFull(r.out, data); err != nil {
		return nil, fmt.Errorf("git cat-file --batch %s: %w", id, err)
	}
	return data[:size], nil
}

func (r *blobReader) close() {
	if r.cmd == nil {
		return
	}
	_ = r.stdin.Close()
	_ = r.cmd.Wait()
}

func looksLikeOID(value string) bool {
	if len(value) < 16 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') && (r < 'A' || r > 'F') {
			return false
		}
	}
	return true
}

// DiffStats returns file and line counts for the given range. An empty head
// compares the working tree against base. Binary files count toward Files but
// not line totals.
func DiffStats(base, head string) (ChangeStats, error) {
	rangeSpec := base
	if head != "" {
		rangeSpec = base + "..." + head
	}
	out, err := run("diff", "--numstat", "--end-of-options", rangeSpec)
	if err != nil {
		return ChangeStats{}, err
	}
	var stats ChangeStats
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		var added, deleted string
		if _, err := fmt.Sscanf(line, "%s\t%s", &added, &deleted); err != nil {
			continue
		}
		stats.Files++
		if added != "-" {
			var n int
			_, _ = fmt.Sscanf(added, "%d", &n)
			stats.Additions += n
		}
		if deleted != "-" {
			var n int
			_, _ = fmt.Sscanf(deleted, "%d", &n)
			stats.Deletions += n
		}
	}
	if head == "" {
		root, _ := RepoRoot()
		untracked, _ := run("ls-files", "--others", "--exclude-standard", "-z")
		for _, path := range strings.Split(untracked, "\x00") {
			if path == "" {
				continue
			}
			stats.Files++
			full := filepath.Join(root, path)
			if info, err := os.Lstat(full); err == nil && info.Mode()&os.ModeSymlink != 0 {
				stats.Additions++
				continue
			}
			data, err := os.ReadFile(full)
			if err != nil || bytes.IndexByte(data, 0) >= 0 {
				continue
			}
			if len(data) > 0 {
				stats.Additions += bytes.Count(data, []byte{'\n'})
				if data[len(data)-1] != '\n' {
					stats.Additions++
				}
			}
		}
	}
	return stats, nil
}

// LocalState identifies the checked-out branch and every local Git input that
// can change the review (HEAD, index, worktree, and untracked paths).
type LocalState struct {
	Branch      string
	Fingerprint string
}

type WorktreeSummary struct {
	Staged, Unstaged, Untracked int
}

func (s WorktreeSummary) Total() int { return s.Staged + s.Unstaged + s.Untracked }

type LocalSnapshot struct {
	State    LocalState
	Worktree WorktreeSummary
}

// CurrentLocalSnapshot derives branch, fingerprint, and worktree counts from
// one porcelain-v2 scan. The fingerprint additionally hashes only unstaged
// tracked files and untracked files, so repeated dirty edits trigger polling
// without reading clean tracked content.
func CurrentLocalSnapshot() (LocalSnapshot, error) {
	status, err := run("status", "--porcelain=v2", "--branch", "-z", "--untracked-files=normal")
	if err != nil {
		return LocalSnapshot{}, err
	}
	snapshot := LocalSnapshot{State: LocalState{Branch: "HEAD"}}
	var dirtyPaths []string
	hasUntracked := false
	for _, record := range strings.Split(status, "\x00") {
		if value, ok := strings.CutPrefix(record, "# branch.head "); ok {
			if value != "(detached)" {
				snapshot.State.Branch = value
			}
			continue
		}
		if strings.HasPrefix(record, "? ") {
			snapshot.Worktree.Untracked++
			hasUntracked = true
			continue
		}
		if len(record) >= 4 && (record[0] == '1' || record[0] == '2' || record[0] == 'u') {
			if record[2] != '.' {
				snapshot.Worktree.Staged++
			}
			if record[3] != '.' {
				snapshot.Worktree.Unstaged++
				if path := porcelainV2Path(record); path != "" {
					dirtyPaths = append(dirtyPaths, path)
				}
			}
		}
	}

	if hasUntracked {
		untracked, err := run("ls-files", "--others", "--exclude-standard", "--full-name", "-z")
		if err != nil {
			return LocalSnapshot{}, err
		}
		for _, path := range strings.Split(untracked, "\x00") {
			if path != "" {
				dirtyPaths = append(dirtyPaths, path)
			}
		}
	}
	fingerprint := sha256.New()
	_, _ = fingerprint.Write([]byte(status))
	if len(dirtyPaths) > 0 {
		root, err := RepoRoot()
		if err != nil {
			return LocalSnapshot{}, err
		}
		for _, path := range dirtyPaths {
			_, _ = fingerprint.Write([]byte{'\x00'})
			_, _ = fingerprint.Write([]byte(path))
			_, _ = fingerprint.Write([]byte{'\x00'})
			_, _ = fingerprint.Write([]byte(workingTreeHash(filepath.Join(root, path))))
		}
	}
	snapshot.State.Fingerprint = hex.EncodeToString(fingerprint.Sum(nil))
	return snapshot, nil
}

func porcelainV2Path(record string) string {
	fields := 0
	switch record[0] {
	case '1':
		fields = 9
	case '2':
		fields = 10
	case 'u':
		fields = 11
	default:
		return ""
	}
	parts := strings.SplitN(record, " ", fields)
	if len(parts) != fields {
		return ""
	}
	return parts[fields-1]
}

func CurrentLocalState() (LocalState, error) {
	snapshot, err := CurrentLocalSnapshot()
	return snapshot.State, err
}

// WorktreeStatus summarizes index, worktree, and untracked entries.
func WorktreeStatus() (WorktreeSummary, error) {
	snapshot, err := CurrentLocalSnapshot()
	return snapshot.Worktree, err
}

// HasUncommittedChanges reports whether the index, worktree, or untracked files differ from HEAD.
func HasUncommittedChanges() (bool, error) {
	out, err := run("status", "--porcelain", "--untracked-files=normal")
	return out != "", err
}

// HasChanges reports whether base...head contains any changed paths.
func HasChanges(base, head string) (bool, error) {
	if done := debugtime.Start("git diff --quiet"); done != nil {
		defer done()
	}
	cmd := exec.Command("git", "diff", "--quiet", "--end-of-options", base+"..."+head, "--")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return true, nil
		}
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return false, fmt.Errorf("git diff --quiet: %w: %s", err, detail)
		}
		return false, fmt.Errorf("git diff --quiet: %w", err)
	}
	return false, nil
}

// ChangedFile is one entry in base...HEAD.
type ChangedFile struct {
	Status  string
	Path    string
	OldPath string
	// Fingerprint identifies this file's diff content. It changes only when
	// this file's own diff changes, so reviewed marks survive commits that
	// touch other files.
	Fingerprint string
}

// ChangedFilesRange returns changed paths in the given range. An empty head
// compares the working tree against base and includes untracked files.
func ChangedFilesRange(base, head string) ([]ChangedFile, error) {
	rangeSpec := base
	if head != "" {
		rangeSpec = base + "..." + head
	}
	// --raw carries the pre/post blob IDs alongside the status, which gives
	// each file a diff fingerprint at no extra cost.
	out, err := run("diff", "--raw", "-z", "--end-of-options", rangeSpec)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	var files []ChangedFile
	var root string
	for i := 0; i < len(parts) && parts[i] != ""; {
		meta := strings.Fields(strings.TrimPrefix(parts[i], ":"))
		i++
		// :<srcmode> <dstmode> <srcblob> <dstblob> <status>
		if len(meta) < 5 || i >= len(parts) {
			break
		}
		srcBlob, dstBlob, status := meta[2], meta[3], meta[4]
		file := ChangedFile{Status: status, Path: parts[i]}
		i++
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i >= len(parts) {
				break
			}
			file.OldPath, file.Path = file.Path, parts[i]
			i++
		}
		if root == "" {
			// Paths in --raw output are repo-root relative; resolve the root
			// once per scan so hashing works from subdirectory launches too.
			root, _ = RepoRoot()
		}
		file.Fingerprint = fileFingerprint(srcBlob, dstBlob, root, file.Path)
		if head == "" {
			if info, err := os.Stat(filepath.Join(root, file.Path)); err == nil && info.IsDir() {
				file.Fingerprint += ":" + workingTreeHash(filepath.Join(root, file.Path))
			}
		}
		files = append(files, file)
	}
	if head == "" {
		if conflicts, err := run("diff", "--name-only", "--diff-filter=U", "-z"); err == nil && conflicts != "" {
			byPath := make(map[string]int, len(files))
			for i := range files {
				byPath[files[i].Path] = i
			}
			for _, path := range strings.Split(conflicts, "\x00") {
				if path == "" {
					continue
				}
				if i, ok := byPath[path]; ok {
					files[i].Status = "U"
					continue
				}
				files = append(files, ChangedFile{Status: "U", Path: path, Fingerprint: "conflict:" + workingTreeHash(filepath.Join(root, path))})
			}
		}
		untracked, err := run("ls-files", "--others", "--exclude-standard", "-z")
		if err != nil {
			return nil, err
		}
		if root == "" {
			root, _ = RepoRoot()
		}
		for _, path := range strings.Split(untracked, "\x00") {
			if path == "" {
				continue
			}
			files = append(files, ChangedFile{Status: "A", Path: path, Fingerprint: "untracked:" + workingTreeHash(filepath.Join(root, path))})
		}
	}
	return files, nil
}

// fileFingerprint identifies a file's diff content. Blob IDs alone cover
// committed revisions; an uncommitted post-image has no blob, so the working
// tree's content is hashed instead. An unreadable file (a deletion) keeps the
// null ID, which is still stable for that state.
func fileFingerprint(srcBlob, dstBlob, root, path string) string {
	if strings.Trim(dstBlob, "0") == "" {
		if root != "" {
			path = filepath.Join(root, path)
		}
		if sum := workingTreeHash(path); sum != "" {
			dstBlob = sum
		}
	}
	return srcBlob + ":" + dstBlob
}

type hashMemoEntry struct {
	modTime time.Time
	size    int64
	sum     string
}

// hashMemo caches working-tree hashes by absolute path; scans re-run on every
// refresh and re-reading each uncommitted file in full every time adds up.
var (
	hashMemoMu sync.Mutex
	hashMemo   = map[string]hashMemoEntry{}
)

// workingTreeHash hashes a working-tree file, memoized on (mtime, size).
func workingTreeHash(path string) string {
	info, err := os.Lstat(path)
	if err != nil {
		return ""
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return ""
		}
		sum := sha256.Sum256([]byte(target))
		return hex.EncodeToString(sum[:])
	}
	hashMemoMu.Lock()
	entry, ok := hashMemo[path]
	hashMemoMu.Unlock()
	if ok && !info.IsDir() && entry.modTime.Equal(info.ModTime()) && entry.size == info.Size() {
		return entry.sum
	}
	var data []byte
	if info.IsDir() {
		data, err = exec.Command("git", "--no-optional-locks", "-C", path, "status", "--porcelain=v2", "--branch", "-z", "--untracked-files=normal").Output()
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	entry = hashMemoEntry{modTime: info.ModTime(), size: info.Size(), sum: hex.EncodeToString(sum[:])}
	hashMemoMu.Lock()
	hashMemo[path] = entry
	hashMemoMu.Unlock()
	return entry.sum
}

// FileDiffRange returns the colorized base...head patch for selected paths.
// An empty head compares through the working tree and includes selected
// untracked files without changing the index.
func FileDiffRange(base, head string, paths ...string) (string, error) {
	rangeSpec := base
	if head != "" {
		rangeSpec = base + "..." + head
	}
	args := []string{"diff", "--color=always", "--end-of-options", rangeSpec, "--"}
	args = append(args, paths...)
	out, err := run(args...)
	if err != nil {
		return "", err
	}
	if head == "" {
		untracked, _ := run("ls-files", "--others", "--exclude-standard", "-z")
		untrackedSet := map[string]bool{}
		for _, path := range strings.Split(untracked, "\x00") {
			untrackedSet[path] = path != ""
		}
		selected := paths
		if len(selected) == 0 {
			selected = make([]string, 0, len(untrackedSet))
			for path := range untrackedSet {
				selected = append(selected, path)
			}
			sort.Strings(selected)
		}
		for _, path := range selected {
			if !untrackedSet[path] {
				continue
			}
			cmd := exec.Command("git", "diff", "--no-index", "--color=always", "--", os.DevNull, path)
			data, diffErr := cmd.Output()
			var exitErr *exec.ExitError
			if diffErr != nil && !(errors.As(diffErr, &exitErr) && exitErr.ExitCode() == 1) {
				continue
			}
			if len(data) > 0 {
				if out != "" {
					out += "\n"
				}
				out += strings.TrimSpace(string(data))
			}
		}
	}
	return truncate(out, 800), nil
}

// Show returns the full `git show` for a commit (stat + colorized patch),
// capped to a sane number of lines.
func Show(sha string) (string, error) {
	out, err := run("show", "--color=always", "--stat", "-p", "--end-of-options", sha)
	if err != nil {
		return "", err
	}
	return truncate(out, 800), nil
}

func truncate(s string, maxLines int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], "… (truncated)")
	}
	return strings.Join(lines, "\n")
}

// FetchPull fetches a GitHub pull ref and its base without changing HEAD,
// the index, or the worktree. It returns the namespaced local head ref.
func FetchPull(number int, base string) (string, string, error) {
	if done := debugtime.Start("git fetch pull"); done != nil {
		defer done()
	}
	if number <= 0 {
		return "", "", fmt.Errorf("invalid pull request number %d", number)
	}
	if _, err := run("check-ref-format", "--branch", base); err != nil {
		return "", "", fmt.Errorf("invalid pull request base %q", base)
	}
	headRef := fmt.Sprintf("refs/live-pr/pulls/%d/head", number)
	baseSpec := fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", base, base)
	headSpec := fmt.Sprintf("+refs/pull/%d/head:%s", number, headRef)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "fetch", "--no-tags", "origin", baseSpec, headSpec)
	noPrompt(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("git fetch PR #%d: %w: %s", number, err, strings.TrimSpace(string(out)))
	}
	oid, err := run("rev-parse", headRef)
	if err != nil {
		return "", "", fmt.Errorf("resolve fetched PR #%d: %w", number, err)
	}
	return headRef, oid, nil
}

// CheckoutPullHead checks out the head branch of a same-repository pull
// request with plain git, mirroring gh pr checkout's non-fork path: fetch the
// branch from origin, then switch to a local tracking branch, fast-forwarding
// one that already exists (a diverged branch fails the same way it does under
// gh). Fork heads need gh's cross-repository remote wiring and must not come
// here.
func CheckoutPullHead(branch string) error {
	if done := debugtime.Start("git checkout pull head"); done != nil {
		defer done()
	}
	if _, err := run("check-ref-format", "--branch", branch); err != nil {
		return fmt.Errorf("invalid pull request head %q", branch)
	}
	refSpec := fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", branch, branch)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "fetch", "--no-tags", "origin", refSpec)
	noPrompt(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git fetch %s: %w: %s", branch, err, strings.TrimSpace(string(out)))
	}
	if _, err := run("rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		if _, err := run("switch", "--end-of-options", branch); err != nil {
			return err
		}
		_, err := run("merge", "--ff-only", "--end-of-options", "refs/remotes/origin/"+branch)
		return err
	}
	_, err := run("switch", "-c", branch, "--track", "--end-of-options", "origin/"+branch)
	return err
}
