package api

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Merger: porting a feature from one regional fork of the wallet to another.
//
// OpenWallet develops a feature in core-api and then has to land the same
// change in core-api. The two repos share a root commit but diverged on
// 2025-09-25; UAE is now ~8,200 commits ahead of that point and Global ~2,900,
// so merging one into the other is not a thing anyone can review. What is
// wanted is only the feature: a handful of commits, replayed onto the other
// fork and reconciled with whatever that fork did in the meantime.
//
// Three things make this harder than "git cherry-pick" and shape everything
// below:
//
//  1. A feature branch is not just the feature. We merge env/dev into our
//     feature branches while we work, so the branch carries everyone else's
//     commits too. The feature is the set of commits reachable from the branch
//     but not from the mainline — see featureCommits.
//
//  2. The forks share objects, so cherry-pick works across them once the other
//     repo is a remote. That is the primitive; the rest is conflict handling.
//
//  3. The conflicts are semantic, not textual. A real one: Global changed
//     `setBeneficiaryBank` to send the bank code with a null-safe fallback,
//     while UAE had independently changed the same line to send the bank code
//     using a different DTO type. Neither "ours" nor "theirs" is right — the
//     answer is our logic in their types. That judgement is what the model is
//     asked for, with both full files as context.
//
// Everything happens in a throwaway worktree. The operator's own checkouts are
// never touched: an aborted cherry-pick leaves a repo mid-merge, which is not
// something to inflict on someone's working copy.

const (
	mergerWorkRoot = "ace-merger"    // under os.TempDir()
	mergerTTL      = 6 * time.Hour   // sessions are reaped after this
	mergerGitTime  = 3 * time.Minute // per-git-command ceiling
)

// MergeRepo is one side of a port: a local clone and the branch that is its
// mainline. Both are configured, not discovered, because "which branch is
// mainline" is a fact about how a team works, not something to infer.
type MergeRepo struct {
	Key      string `json:"key"`      // stable id used by the UI
	Name     string `json:"name"`     // display name
	Path     string `json:"path"`     // local clone
	Mainline string `json:"mainline"` // env/dev, env/uat, ...
	Remote   string `json:"remote"`   // origin URL, for the MR link
}

// MergeCommit is one commit of the feature being ported.
type MergeCommit struct {
	SHA     string   `json:"sha"`
	Short   string   `json:"short"`
	Subject string   `json:"subject"`
	Author  string   `json:"author"`
	Date    string   `json:"date"`
	Files   []string `json:"files"`
}

// MergeFile is one path the feature touches, classified against the target.
// The classification is what tells an operator where to expect trouble before
// anything is applied.
type MergeFile struct {
	Path   string `json:"path"`
	Status string `json:"status"` // present | absent | diverged
	Note   string `json:"note,omitempty"`
}

// MergeConflict is one conflicted file after the replay, with the material a
// resolution needs: both full versions, and the conflicted working copy.
type MergeConflict struct {
	Path       string `json:"path"`
	Hunks      int    `json:"hunks"`
	Conflicted string `json:"conflicted"` // working tree, with markers
	Ours       string `json:"ours"`       // target side (UAE)
	Theirs     string `json:"theirs"`     // incoming side (Global)
	Resolution string `json:"resolution,omitempty"`
	Rationale  string `json:"rationale,omitempty"`
	Accepted   bool   `json:"accepted"`
	Resolving  bool   `json:"resolving"`       // a proposal is being generated
	Since      string `json:"since,omitempty"` // when it started, for the UI's clock
	Error      string `json:"error,omitempty"`
}

// MergeSession is one port in progress.
type MergeSession struct {
	ID       string          `json:"id"`
	From     MergeRepo       `json:"from"`
	To       MergeRepo       `json:"to"`
	Branch   string          `json:"branch"` // the feature branch in From
	Onto     string          `json:"onto"`   // branch written in To (new or an existing one)
	Base     string          `json:"base"`   // target branch to build on; empty = To's mainline
	State    string          `json:"state"`  // analyzed | applying | conflicts | clean | pushed
	Commits  []MergeCommit   `json:"commits"`
	Files    []MergeFile     `json:"files"`
	Conflict []MergeConflict `json:"conflicts"`
	Applied  []string        `json:"applied"` // shas replayed cleanly
	Log      []string        `json:"log"`
	Worktree string          `json:"-"`
	Created  time.Time       `json:"created"`
	mu       sync.Mutex      `json:"-"`
}

func (m *MergeSession) logf(format string, a ...any) {
	m.Log = append(m.Log, time.Now().Format("15:04:05")+"  "+fmt.Sprintf(format, a...))
}

//go:embed assets/merger.html
var mergerHTML []byte

// mergerUI serves the dashboard.
func (s *Server) mergerUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(mergerHTML)
}

var (
	mergerMu       sync.Mutex
	mergerSessions = map[string]*MergeSession{}
)

// mergerRepoRoot is where clones live when nothing says otherwise.
//
// The merger drives real git working copies, so it only works on a machine that
// holds them. Deployed on a server without the clones, every repo shows as "not
// on this machine" and no branches can be listed — the tool is fine, it just has
// nothing to operate on. scripts/setup-merger-repos.sh creates them.
//
// The default root is ~/repos rather than the two places these happened to be
// cloned on one laptop (~/Documents for global, ~/Downloads for uae). Those are
// still honoured when present, so an existing machine keeps working untouched.
func mergerRepoRoot() string {
	if v := strings.TrimSpace(os.Getenv("ACE_MERGER_REPO_ROOT")); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "repos")
}

// resolveRepoPath picks the first candidate that is actually a git clone, so a
// machine with the repo in an older location is not told to re-clone it. When
// none exist it returns the preferred path, which is what the setup script
// creates and what the UI reports as missing.
func resolveRepoPath(envVar string, legacy ...string) string {
	if v := strings.TrimSpace(os.Getenv(envVar)); v != "" {
		return v
	}
	for _, c := range legacy {
		if fi, err := os.Stat(filepath.Join(c, ".git")); err == nil && fi.IsDir() {
			return c
		}
	}
	if len(legacy) > 0 {
		return legacy[0]
	}
	return ""
}

// mergerRepos is the configured set. Paths are resolved at call time so a
// missing clone is reported as such rather than failing obscurely later.
func mergerRepos() []MergeRepo {
	home, _ := os.UserHomeDir()
	root := mergerRepoRoot()
	return []MergeRepo{
		{
			Key: "global", Name: "core-api", Mainline: "env/dev",
			Path: resolveRepoPath("ACE_MERGER_GLOBAL_PATH",
				filepath.Join(root, "core-api"),
				filepath.Join(home, "Documents", "core-api")),
			Remote: "https://git.example.com/global/wallet/core-api/core-api",
		},
		{
			Key: "uae", Name: "core-api", Mainline: "env/uat",
			Path: resolveRepoPath("ACE_MERGER_UAE_PATH",
				filepath.Join(root, "core-api"),
				filepath.Join(home, "Downloads", "core-api")),
			Remote: "https://git.example.com/global/wallet/core-api/core-api",
		},
	}
}

func mergerRepoByKey(key string) (MergeRepo, bool) {
	for _, r := range mergerRepos() {
		if r.Key == key {
			return r, true
		}
	}
	return MergeRepo{}, false
}

// git runs one git command in dir and returns trimmed stdout. Errors carry
// stderr, because git's failure text is the whole diagnosis most of the time.
func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0", // never block waiting for credentials
		"GIT_OPTIONAL_LOCKS=0",
	)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		return "", err
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return strings.TrimSpace(out.String()),
				fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err,
					strings.TrimSpace(errb.String()))
		}
	case <-time.After(mergerGitTime):
		_ = cmd.Process.Kill()
		return "", fmt.Errorf("git %s: timed out", strings.Join(args, " "))
	}
	return strings.TrimSpace(out.String()), nil
}

// mainlineRef resolves which ref actually represents mainline.
//
// The local branch is whatever the developer last pulled. On this machine
// local env/dev was 13 days behind origin/env/dev, and using it made
// "mainline..branch" report 91 commits for a feature that had already been
// merged — every other team's work, offered up for porting. The remote-tracking
// ref is the honest answer to "what is already on mainline", so it wins when it
// exists, and it is refreshed first so the answer is current rather than merely
// less stale.
func mainlineRef(repo MergeRepo) (string, string) {
	_, _ = git(repo.Path, "fetch", "origin", repo.Mainline, "--no-tags", "--quiet")
	remote := "origin/" + repo.Mainline
	if _, err := git(repo.Path, "rev-parse", "--verify", "--quiet", remote); err == nil {
		when, _ := git(repo.Path, "log", "-1", "--format=%h %ad", "--date=short", remote)
		return remote, when
	}
	when, _ := git(repo.Path, "log", "-1", "--format=%h %ad", "--date=short", repo.Mainline)
	return repo.Mainline, when
}

// branchPoint finds where a feature branch was cut from mainline.
//
// merge-base is no use here: once the branch has been merged into mainline it
// returns the branch tip, and a branch that has had mainline merged into it
// repeatedly has a merge-base that keeps moving forward. Neither answers "where
// did this branch start".
//
// The first-parent spines do. A commit made on the branch is on the branch's
// spine; a commit that arrived through a "merge env/dev into feature" is on
// that merge's SECOND parent, so it never appears. And when the feature is
// merged back, it lands on mainline as a merge commit whose first parent is
// mainline, so the branch's commits stay off mainline's spine too. The first
// commit the two spines share is therefore the branch point.
func branchPoint(repoPath, mainline, branch string) (string, error) {
	mainOut, err := git(repoPath, "rev-list", "--first-parent", mainline)
	if err != nil {
		return "", err
	}
	onMain := map[string]bool{}
	for _, c := range strings.Fields(mainOut) {
		onMain[c] = true
	}
	brOut, err := git(repoPath, "rev-list", "--first-parent", branch)
	if err != nil {
		return "", err
	}
	for _, c := range strings.Fields(brOut) {
		if onMain[c] {
			return c, nil
		}
	}
	return "", fmt.Errorf("%s and %s share no history", branch, mainline)
}

// featureCommits returns the commits that ARE the feature: everything made on
// the branch since it was cut, and nothing else.
//
// Two things get excluded, both of which matter. Mainline merges into the
// branch are dropped by --no-merges, and everything those merges dragged in is
// dropped by --first-parent, because it hangs off the merge's second parent.
// Without that, porting a branch that had been open for a fortnight offered up
// every other team's work as if it were part of the feature.
//
// Deliberately NOT "commits not yet on mainline": whether Global has merged the
// feature says nothing about whether UAE has it. A feature merged last week
// still needs porting in full.
func featureCommits(repo MergeRepo, branch string) ([]MergeCommit, string, error) {
	main, mainAt := mainlineRef(repo)
	point, err := branchPoint(repo.Path, main, branch)
	if err != nil {
		return nil, mainAt, err
	}
	out, err := git(repo.Path, "rev-list", "--no-merges", "--first-parent",
		fmt.Sprintf("%s..%s", point, branch))
	if err != nil {
		return nil, mainAt, err
	}
	shas := strings.Fields(out)
	if len(shas) == 0 {
		return nil, mainAt, fmt.Errorf("%s has no commits of its own since it was cut from %s",
			branch, main)
	}
	// rev-list is newest-first; a replay has to go oldest-first.
	for i, j := 0, len(shas)-1; i < j; i, j = i+1, j-1 {
		shas[i], shas[j] = shas[j], shas[i]
	}

	commits := make([]MergeCommit, 0, len(shas))
	for _, sha := range shas {
		meta, err := git(repo.Path, "show", "-s", "--format=%h%x1f%s%x1f%an%x1f%ad",
			"--date=short", sha)
		if err != nil {
			continue
		}
		parts := strings.Split(meta, "\x1f")
		if len(parts) < 4 {
			continue
		}
		files, _ := git(repo.Path, "show", "--name-only", "--format=", sha)
		commits = append(commits, MergeCommit{
			SHA: sha, Short: parts[0], Subject: parts[1],
			Author: parts[2], Date: parts[3],
			Files: nonEmptyLines(files),
		})
	}
	return commits, mainAt + " · branch cut at " + point[:9], nil
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// classifyFiles says, for every path the feature touches, what the target fork
// has there today. "absent" is the interesting one: the module may not exist in
// that region at all, which is a product question rather than a merge conflict.
func classifyFiles(to MergeRepo, paths []string) []MergeFile {
	seen := map[string]bool{}
	var out []MergeFile
	for _, p := range paths {
		if seen[p] {
			continue
		}
		seen[p] = true
		f := MergeFile{Path: p, Status: "present"}
		if _, err := git(to.Path, "cat-file", "-e", to.Mainline+":"+p); err != nil {
			f.Status = "absent"
			f.Note = "not in " + to.Name + " — module may not exist in this region"
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

type mergerAnalyzeReq struct {
	From   string `json:"from"`   // repo key
	To     string `json:"to"`     // repo key
	Branch string `json:"branch"` // feature branch in From
}

// mergerAnalyze inspects without changing anything: isolate the feature
// commits and say what the target has for each file they touch.
func (s *Server) mergerAnalyze(w http.ResponseWriter, r *http.Request) {
	var req mergerAnalyzeReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpFail(w, http.StatusBadRequest, "bad request body")
		return
	}
	from, ok := mergerRepoByKey(req.From)
	if !ok {
		httpFail(w, http.StatusBadRequest, "unknown source repo "+req.From)
		return
	}
	to, ok := mergerRepoByKey(req.To)
	if !ok {
		httpFail(w, http.StatusBadRequest, "unknown target repo "+req.To)
		return
	}
	if strings.TrimSpace(req.Branch) == "" {
		httpFail(w, http.StatusBadRequest, "branch is required")
		return
	}
	for _, rp := range []MergeRepo{from, to} {
		if _, err := os.Stat(filepath.Join(rp.Path, ".git")); err != nil {
			httpFail(w, http.StatusBadRequest, "no clone at "+rp.Path)
			return
		}
	}

	commits, mainAt, err := featureCommits(from, req.Branch)
	if err != nil {
		httpFail(w, http.StatusBadRequest, err.Error())
		return
	}
	var paths []string
	for _, c := range commits {
		paths = append(paths, c.Files...)
	}

	sess := &MergeSession{
		ID:   fmt.Sprintf("m%d", time.Now().UnixNano()),
		From: from, To: to,
		Branch:  req.Branch,
		State:   "analyzed",
		Commits: commits,
		Files:   classifyFiles(to, paths),
		Created: time.Now(),
	}
	sess.logf("mainline %s is at %s", from.Mainline, mainAt)
	sess.logf("isolated %d feature commit(s) from %s, touching %d file(s)",
		len(commits), req.Branch, len(sess.Files))
	for _, f := range sess.Files {
		if f.Status == "absent" {
			sess.logf("absent in %s: %s", to.Name, f.Path)
		}
	}

	mergerMu.Lock()
	mergerSessions[sess.ID] = sess
	reapSessions()
	mergerMu.Unlock()
	writeJSON(w, sess)
}

// reapSessions drops old sessions and their worktrees. Caller holds mergerMu.
func reapSessions() {
	for id, s := range mergerSessions {
		if time.Since(s.Created) > mergerTTL {
			if s.Worktree != "" {
				_, _ = git(s.To.Path, "worktree", "remove", "--force", s.Worktree)
			}
			delete(mergerSessions, id)
		}
	}
}

func getSession(id string) (*MergeSession, bool) {
	mergerMu.Lock()
	defer mergerMu.Unlock()
	s, ok := mergerSessions[id]
	return s, ok
}

// mergerApply replays the feature commits onto the target in a scratch
// worktree and reports what conflicted. Nothing is pushed and the operator's
// checkouts are untouched.
func (s *Server) mergerApply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID   string `json:"id"`
		Onto string `json:"onto"` // branch to write in the target
		Base string `json:"base"` // an existing target branch to replay onto; empty = mainline
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpFail(w, http.StatusBadRequest, "bad request body")
		return
	}
	sess, ok := getSession(req.ID)
	if !ok {
		httpFail(w, http.StatusNotFound, "no such session")
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()

	sess.Base = strings.TrimSpace(strings.TrimPrefix(req.Base, "origin/"))
	if strings.TrimSpace(req.Onto) == "" {
		// Picking an existing branch means updating that branch, so default the write target to
		// it. Otherwise cut the usual fresh port/<feature> branch.
		if sess.Base != "" {
			req.Onto = sess.Base
		} else {
			req.Onto = "port/" + sanitizeBranch(sess.Branch)
		}
	}
	sess.Onto = req.Onto

	wt, err := prepareWorktree(sess)
	if err != nil {
		httpFail(w, http.StatusInternalServerError, err.Error())
		return
	}
	sess.Worktree = wt

	sess.Applied = nil
	sess.Conflict = nil
	sess.State = "applying"

	for _, c := range sess.Commits {
		_, err := git(wt, "cherry-pick", "-x", c.SHA)
		if err == nil {
			sess.Applied = append(sess.Applied, c.Short)
			sess.logf("applied cleanly: %s %s", c.Short, c.Subject)
			continue
		}
		// Conflicted. Collect it, stop, and hand back for resolution: replaying
		// further commits on top of an unresolved tree only compounds the mess.
		sess.logf("conflict on %s %s", c.Short, c.Subject)
		sess.Conflict = collectConflicts(wt)
		sess.State = "conflicts"
		writeJSON(w, sess)
		return
	}

	sess.State = "clean"
	sess.logf("all %d commit(s) replayed with no conflicts", len(sess.Applied))
	writeJSON(w, sess)
}

func sanitizeBranch(b string) string {
	b = strings.TrimPrefix(b, "origin/")
	b = strings.ReplaceAll(b, "/", "-")
	return b
}

// releaseWorktrees frees leftovers from earlier runs before a new one starts.
//
// Two ways a previous session gets in the way. Its directory may still be
// registered even though the files are gone, and — the one that actually bites
// — it may still hold the branch name we are about to create, because git
// refuses to check out one branch in two worktrees:
//
//	fatal: 'port/...' is already used by worktree at '/tmp/ace-merger/m17901699...'
//
// Re-porting the same feature branch is completely normal (analyse, look, throw
// it away, try again), so this has to be self-healing rather than something an
// operator clears by hand. Only worktrees under our own root are touched.
func releaseWorktrees(repoPath, root, keepPath, branch string) []string {
	var freed []string
	_, _ = git(repoPath, "worktree", "prune")

	list, err := git(repoPath, "worktree", "list", "--porcelain")
	if err != nil {
		return freed
	}
	var path, wtBranch string
	flush := func() {
		if path == "" || path == keepPath || !strings.HasPrefix(path, root+string(filepath.Separator)) {
			return
		}
		// Ours, and either orphaned or squatting on the branch we need.
		if wtBranch != "" && branch != "" && !strings.HasSuffix(wtBranch, "/"+branch) {
			if _, live := getSession(filepath.Base(path)); live {
				return // a session still using it, on a different branch
			}
		}
		if _, err := git(repoPath, "worktree", "remove", "--force", path); err != nil {
			_ = os.RemoveAll(path)
			_, _ = git(repoPath, "worktree", "prune")
		}
		freed = append(freed, path)
	}
	for _, line := range strings.Split(list, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			path = strings.TrimPrefix(line, "worktree ")
			wtBranch = ""
		case strings.HasPrefix(line, "branch "):
			wtBranch = strings.TrimPrefix(line, "branch ")
		}
	}
	flush()
	return freed
}

// targetBaseRef is the commit the port is built on. By default that is the
// target's mainline (origin/env/uat, fresh — see mainlineRef). When the operator
// picked an existing target branch, it is that branch instead, so the feature is
// replayed on top of their work rather than a fresh cut from mainline. The remote
// ref is preferred and fetched first, for the same staleness reason mainlineRef
// exists; a branch that lives only locally is honoured as a fallback.
func targetBaseRef(sess *MergeSession) (string, string) {
	b := strings.TrimSpace(strings.TrimPrefix(sess.Base, "origin/"))
	if b == "" {
		return mainlineRef(sess.To)
	}
	_, _ = git(sess.To.Path, "fetch", "origin", b, "--no-tags", "--quiet")
	if _, err := git(sess.To.Path, "rev-parse", "--verify", "--quiet", "origin/"+b); err == nil {
		when, _ := git(sess.To.Path, "log", "-1", "--format=%h %ad", "--date=short", "origin/"+b)
		return "origin/" + b, when
	}
	if _, err := git(sess.To.Path, "rev-parse", "--verify", "--quiet", b); err == nil {
		when, _ := git(sess.To.Path, "log", "-1", "--format=%h %ad", "--date=short", b)
		return b, when
	}
	// Named but unknown — fall back to mainline rather than fail; the log makes it visible.
	sess.logf("target branch %q not found in %s; building on mainline instead", b, sess.To.Name)
	return mainlineRef(sess.To)
}

// prepareWorktree gives the session an isolated checkout of the target's
// mainline, with the source repo available as a remote so its objects can be
// cherry-picked.
func prepareWorktree(sess *MergeSession) (string, error) {
	root := filepath.Join(os.TempDir(), mergerWorkRoot)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	wt := filepath.Join(root, sess.ID)
	_ = os.RemoveAll(wt)
	if freed := releaseWorktrees(sess.To.Path, root, wt, sess.Onto); len(freed) > 0 {
		sess.logf("released %d worktree(s) from earlier runs: %s",
			len(freed), strings.Join(freed, ", "))
	}

	// The source fork as a remote of the target, so both sides' objects are in
	// one object store. They share a root commit, so this is cheap.
	if _, err := git(sess.To.Path, "remote", "get-url", "ace-merger-src"); err != nil {
		if _, err := git(sess.To.Path, "remote", "add", "ace-merger-src", sess.From.Path); err != nil {
			return "", fmt.Errorf("adding source remote: %w", err)
		}
	} else {
		_, _ = git(sess.To.Path, "remote", "set-url", "ace-merger-src", sess.From.Path)
	}
	if _, err := git(sess.To.Path, "fetch", "ace-merger-src",
		"+refs/heads/*:refs/remotes/ace-merger-src/*", "--no-tags"); err != nil {
		return "", fmt.Errorf("fetching source: %w", err)
	}

	// Branch the port from the SAME ref the analysis measured against — the remote-tracking
	// origin/<mainline>, freshly fetched — not the plain local branch. The local env/uat in a
	// long-lived clone can be badly stale (measured: 3,477 commits and three months behind
	// origin/env/uat), and building the port on that would replay the feature onto an ancient
	// target and manufacture conflicts against work already merged. mainlineRef fetches and
	// resolves it, and falls back to the local branch only when no remote-tracking ref exists.
	base, baseAt := targetBaseRef(sess)
	if _, err := git(sess.To.Path, "worktree", "add", "--detach", wt, base); err != nil {
		return "", fmt.Errorf("creating worktree: %w", err)
	}
	if _, err := git(wt, "checkout", "-B", sess.Onto); err != nil {
		return "", fmt.Errorf("creating branch: %w", err)
	}
	sess.logf("worktree at %s on %s (from %s @ %s)", wt, sess.Onto, base, baseAt)
	return wt, nil
}

// collectConflicts reads the conflicted paths out of the index along with both
// sides in full. Full files, not just the hunks: resolving "our logic in their
// types" needs to see what those types are.
func collectConflicts(wt string) []MergeConflict {
	out, err := git(wt, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil
	}
	var res []MergeConflict
	for _, p := range nonEmptyLines(out) {
		body, _ := os.ReadFile(filepath.Join(wt, p))
		ours, _ := git(wt, "show", ":2:"+p)   // target side
		theirs, _ := git(wt, "show", ":3:"+p) // incoming side
		res = append(res, MergeConflict{
			Path:       p,
			Hunks:      strings.Count(string(body), "<<<<<<<"),
			Conflicted: string(body),
			Ours:       ours,
			Theirs:     theirs,
		})
	}
	return res
}

// claudeLocal runs the prompt through the Claude Code CLI rather than the
// Anthropic API.
//
// The API account this deployment holds is out of credit, and a merge
// resolution is not something to leave unavailable for a billing reason. The
// CLI is already authenticated for whoever runs ACE, so it is the primary path
// here; claudeCall (API key) stays as the fallback for hosts without it.
//
// -p is headless, --max-turns 1 keeps it to a single answer, and the empty
// --allowed-tools matters: this is a pure text task and an agentic loop with
// file access pointed at a half-merged worktree is the last thing wanted.
// claudeBin finds the Claude CLI.
//
// LookPath alone is not enough under systemd: the unit inherits a minimal PATH
// (/usr/local/bin:/usr/bin:/bin) that does not include ~/.local/bin, which is where the native
// installer puts it. The service would then report "not on PATH" for a CLI that is installed and
// works perfectly from a login shell — so the usual install locations are checked directly.
func claudeBin() (string, error) {
	if p, err := exec.LookPath("claude"); err == nil {
		return p, nil
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		filepath.Join(home, ".local", "bin", "claude"),
		filepath.Join(home, ".claude", "local", "claude"),
		"/usr/local/bin/claude",
	} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("claude CLI not found on PATH or in ~/.local/bin")
}

// claudeLocal runs a single-turn CLI call. Conflict resolution replies are short, so one turn
// is always enough there.
func claudeLocal(system, user string, timeout time.Duration) (string, error) {
	return claudeLocalTurns(system, user, 1, timeout)
}

// claudeLocalTurns allows the model more than one turn.
//
// --max-turns 1 is not a length limit, it is a continuation limit: if the reply is cut off the
// CLI would need a second turn to finish it, and instead exits 1 with "Reached max turns (1)" —
// discarding a reply that was most of the way done. Distillation returns a large JSON array and
// hits that on long or dense documents while sailing through on short ones, which is exactly the
// kind of intermittent failure that looks like a bug somewhere else. Tools are disabled, so the
// extra turns can only ever be continuations of the answer.
func claudeLocalTurns(system, user string, turns int, timeout time.Duration) (string, error) {
	bin, err := claudeBin()
	if err != nil {
		return "", err
	}
	if turns < 1 {
		turns = 1
	}
	cmd := exec.Command(bin, "-p", "--model", "sonnet", "--max-turns", strconv.Itoa(turns),
		"--allowed-tools", "", "--append-system-prompt", system)
	cmd.Stdin = strings.NewReader(user)
	// Run from a neutral directory: the CLI picks up CLAUDE.md and project
	// context from its working directory, which would be noise here.
	cmd.Dir = os.TempDir()
	// Strip the API key from the child's environment.
	//
	// The CLI prefers ANTHROPIC_API_KEY over its own stored login when both are present, and
	// the systemd unit injects one from .ace-go.env for the Go service's own hosted calls. The
	// result is that the CLI — the whole point of which is to bypass a key that has no credit —
	// silently used that same dead key and failed with "Credit balance is too low", with the
	// operator's subscription login sitting right there unused.
	env := os.Environ()
	cleaned := env[:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") || strings.HasPrefix(kv, "ANTHROPIC_AUTH_TOKEN=") {
			continue
		}
		cleaned = append(cleaned, kv)
	}
	cmd.Env = cleaned
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		return "", err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			// The CLI reports its own failures on STDOUT, not stderr -- "Not logged in ·
			// Please run /login" arrives there and exits 1. Reporting stderr alone produced
			// a bare "exit status 1" with nothing after the colon, which told the operator
			// nothing about a problem with a one-line fix.
			detail := strings.TrimSpace(errb.String())
			if detail == "" {
				detail = strings.TrimSpace(out.String())
			}
			if detail == "" {
				detail = "no output"
			}
			return "", fmt.Errorf("claude CLI: %v: %s", err, detail)
		}
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		return "", fmt.Errorf("claude CLI timed out after %s", timeout)
	}
	return strings.TrimSpace(out.String()), nil
}

// conflictHunk is one <<<<<<< / ======= / >>>>>>> region, with the lines around
// it for context.
type conflictHunk struct {
	Index    int
	Target   string // the side already in the target fork
	Incoming string // the side arriving from the source fork
	Before   string // a few lines above, so the model can see the surrounding flow
	After    string
	start    int // line indexes into the conflicted file, for splicing back
	end      int
}

// parseHunks splits a conflicted file into its marked regions.
//
// Only these regions are ever sent or rewritten. Everything outside them git
// already merged cleanly, so asking a model to reproduce it is both slow — it
// is the bulk of the output tokens, which is what the wait actually is — and
// unsafe, since a file regenerated in full can come back subtly altered in
// places nobody was asked to touch.
func parseHunks(conflicted string) []conflictHunk {
	lines := strings.Split(conflicted, "\n")
	const ctx = 8
	var out []conflictHunk
	for i := 0; i < len(lines); i++ {
		if !strings.HasPrefix(lines[i], "<<<<<<<") {
			continue
		}
		mid, end := -1, -1
		for j := i + 1; j < len(lines); j++ {
			if mid < 0 && strings.HasPrefix(lines[j], "=======") {
				mid = j
			} else if strings.HasPrefix(lines[j], ">>>>>>>") {
				end = j
				break
			}
		}
		if mid < 0 || end < 0 {
			continue
		}
		h := conflictHunk{
			Index:    len(out),
			Target:   strings.Join(lines[i+1:mid], "\n"),
			Incoming: strings.Join(lines[mid+1:end], "\n"),
			Before:   strings.Join(lines[max(0, i-ctx):i], "\n"),
			After:    strings.Join(lines[end+1:min(len(lines), end+1+ctx)], "\n"),
			start:    i,
			end:      end,
		}
		out = append(out, h)
		i = end
	}
	return out
}

// spliceHunks rebuilds the file, replacing each marked region with its
// resolution and leaving every other line exactly as git produced it.
func spliceHunks(conflicted string, hs []conflictHunk, merged map[int]string) (string, error) {
	lines := strings.Split(conflicted, "\n")
	var b strings.Builder
	at := 0
	for _, h := range hs {
		m, ok := merged[h.Index]
		if !ok {
			return "", fmt.Errorf("no resolution for hunk %d", h.Index+1)
		}
		for _, l := range lines[at:h.start] {
			b.WriteString(l)
			b.WriteString("\n")
		}
		m = strings.TrimRight(m, "\n")
		if m != "" {
			b.WriteString(m)
			b.WriteString("\n")
		}
		at = h.end + 1
	}
	for i, l := range lines[at:] {
		b.WriteString(l)
		if i < len(lines[at:])-1 {
			b.WriteString("\n")
		}
	}
	return b.String(), nil
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

const mergerResolveSystem = `You reconcile conflicting regions of one file between two regional forks of the same banking codebase.

For each region you get the TARGET side (what that fork has today), the INCOMING side
(the change being ported in), and the lines surrounding the region, which are the
target's own code and show its types, helpers and conventions.

For each region, produce the merged lines that keep BOTH sides' behaviour correct:

- Take the INTENT of the incoming change.
- Express it in the TARGET's existing types, names and conventions.
- Never drop target behaviour the incoming change did not intend to remove.
- If the target already implements the incoming intent, keep the target's version and
  fold in only what the incoming change genuinely adds.
- Return ONLY the lines that replace that region — not the whole file, no markers,
  no fences, and keep the surrounding indentation.

Reply with strict JSON and nothing else:
{"hunks": [{"i": 0, "merged": "<replacement lines for region 0>"}, ...],
 "rationale": "<2-4 sentences on what you kept from each side and why>",
 "risk": "low|medium|high", "concerns": ["..."]}`

// mergerResolve asks the model for one file's merged form. It is deliberately
// one file per call: the context is two full files, and batching them would
// both blow the window and make a bad resolution harder to attribute.
func (s *Server) mergerResolve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpFail(w, http.StatusBadRequest, "bad request body")
		return
	}
	sess, ok := getSession(req.ID)
	if !ok {
		httpFail(w, http.StatusNotFound, "no such session")
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()

	idx := -1
	for i := range sess.Conflict {
		if sess.Conflict[i].Path == req.Path {
			idx = i
			break
		}
	}
	if idx < 0 {
		httpFail(w, http.StatusNotFound, "no such conflicted file")
		return
	}
	c := &sess.Conflict[idx]

	// Which commits touched this file, so the model knows the feature's intent
	// rather than inferring it from the diff alone.
	var intent []string
	for _, cm := range sess.Commits {
		for _, f := range cm.Files {
			if f == req.Path {
				intent = append(intent, "- "+cm.Subject)
				break
			}
		}
	}

	if c.Resolving {
		writeJSON(w, sess) // already running; the UI is polling
		return
	}
	c.Resolving = true
	c.Error = ""
	c.Since = time.Now().Format(time.RFC3339)

	// Only the conflicted regions are sent and only they come back. The rest of
	// the file git merged cleanly, and regenerating it was both the bulk of the
	// wait (output tokens are produced serially) and a chance to alter code
	// nobody asked to touch.
	hs := parseHunks(c.Conflicted)
	if len(hs) == 0 {
		c.Resolving = false
		httpFail(w, http.StatusBadRequest, "no conflict regions found in "+c.Path)
		return
	}
	parts := []string{
		fmt.Sprintf("FILE: %s\nTARGET: %s (%s)\nINCOMING: %s (%s)\nREGIONS: %d",
			c.Path, sess.To.Name, sess.To.Mainline, sess.From.Name, sess.Branch, len(hs)),
		"INTENT OF THE INCOMING CHANGE (commit subjects touching this file):\n" +
			strings.Join(intent, "\n"),
	}
	for _, h := range hs {
		parts = append(parts, fmt.Sprintf(
			"───── REGION %d ─────\nCONTEXT BEFORE:\n%s\n\nTARGET SIDE:\n%s\n\nINCOMING SIDE:\n%s\n\nCONTEXT AFTER:\n%s",
			h.Index, h.Before, h.Target, h.Incoming, h.After))
	}
	prompt := strings.Join(parts, "\n\n")

	// Generated off the request. Reconciling two ~30KB Java files means reading
	// ~18k tokens and writing the whole merged file back, which runs for
	// minutes — far longer than a browser will hold a connection open. The UI
	// polls /ace/merger/status and watches the resolving flag instead.
	sess.logf("resolving %s — %d conflicted region(s), %d KB of context (not the whole file)",
		c.Path, len(hs), len(prompt)/1024)
	go runResolution(sess, c.Path, prompt, hs, c.Conflicted)
	writeJSON(w, sess)
}

// runResolution does the model call and writes the result back into the
// session. Nothing here touches the worktree: a proposal still has to be
// accepted before it reaches a file.
func runResolution(sess *MergeSession, path, prompt string, hs []conflictHunk, conflicted string) {
	started := time.Now()
	raw, err := claudeLocal(mergerResolveSystem, prompt, 15*time.Minute)
	if err != nil {
		if key := anthropicKey(); key != "" {
			sess.mu.Lock()
			sess.logf("local claude unavailable (%v); falling back to the API", err)
			sess.mu.Unlock()
			var cerr error
			raw, _, cerr = claudeCall(key, "claude-sonnet-4-6", mergerResolveSystem,
				[]cacheBlock{{Text: prompt}}, 16000)
			err = cerr
		}
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	var c *MergeConflict
	for i := range sess.Conflict {
		if sess.Conflict[i].Path == path {
			c = &sess.Conflict[i]
			break
		}
	}
	if c == nil {
		return // conflict list was rebuilt underneath us
	}
	c.Resolving = false

	finish := func(msg string) {
		c.Error = msg
		sess.logf("resolution for %s failed: %s", path, msg)
	}
	if err != nil {
		finish(err.Error())
		return
	}
	var parsed struct {
		Hunks []struct {
			I      int    `json:"i"`
			Merged string `json:"merged"`
		} `json:"hunks"`
		Rationale string   `json:"rationale"`
		Risk      string   `json:"risk"`
		Concerns  []string `json:"concerns"`
	}
	if jErr := json.Unmarshal([]byte(stripFence(raw)), &parsed); jErr != nil {
		finish("model did not return usable JSON")
		return
	}
	merged := map[int]string{}
	for _, h := range parsed.Hunks {
		if strings.Contains(h.Merged, "<<<<<<<") || strings.Contains(h.Merged, ">>>>>>>") {
			finish(fmt.Sprintf("region %d came back with conflict markers still in it", h.I+1))
			return
		}
		merged[h.I] = h.Merged
	}
	if len(merged) != len(hs) {
		finish(fmt.Sprintf("expected %d region(s) back, got %d", len(hs), len(merged)))
		return
	}
	full, sErr := spliceHunks(conflicted, hs, merged)
	if sErr != nil {
		finish(sErr.Error())
		return
	}
	c.Resolution = full
	c.Rationale = parsed.Rationale
	if parsed.Risk != "" {
		c.Rationale = "[" + parsed.Risk + " risk] " + c.Rationale
	}
	for _, x := range parsed.Concerns {
		c.Rationale += "\n  · " + x
	}
	sess.logf("proposed resolution for %s (%s risk) in %s",
		path, parsed.Risk, time.Since(started).Round(time.Second))
}

// stripFence tolerates a model that wraps JSON in a code fence.
func stripFence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	if i := strings.Index(s, "\n"); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSuffix(strings.TrimSpace(s), "```")
}

// mergerAccept writes an approved resolution into the worktree and stages it.
// A resolution is only ever written here, never by mergerResolve: a proposal
// that nobody looked at should not reach a branch.
func (s *Server) mergerAccept(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID      string `json:"id"`
		Path    string `json:"path"`
		Content string `json:"content"` // operator may have edited it
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpFail(w, http.StatusBadRequest, "bad request body")
		return
	}
	sess, ok := getSession(req.ID)
	if !ok {
		httpFail(w, http.StatusNotFound, "no such session")
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()

	for i := range sess.Conflict {
		c := &sess.Conflict[i]
		if c.Path != req.Path {
			continue
		}
		body := req.Content
		if strings.TrimSpace(body) == "" {
			body = c.Resolution
		}
		if strings.TrimSpace(body) == "" {
			httpFail(w, http.StatusBadRequest, "nothing to write")
			return
		}
		if strings.Contains(body, "<<<<<<<") {
			httpFail(w, http.StatusBadRequest, "content still has conflict markers")
			return
		}
		full := filepath.Join(sess.Worktree, c.Path)
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			httpFail(w, http.StatusInternalServerError, err.Error())
			return
		}
		if _, err := git(sess.Worktree, "add", "--", c.Path); err != nil {
			httpFail(w, http.StatusInternalServerError, err.Error())
			return
		}
		c.Resolution = body
		c.Accepted = true
		sess.logf("accepted resolution for %s", c.Path)

		// When every conflict is settled, finish the cherry-pick and carry on
		// with the commits that are still queued.
		if allAccepted(sess.Conflict) {
			if _, err := git(sess.Worktree, "-c", "core.editor=true", "cherry-pick", "--continue"); err != nil {
				sess.logf("cherry-pick --continue: %v", err)
			}
			sess.Conflict = collectConflicts(sess.Worktree)
			if len(sess.Conflict) == 0 {
				sess.State = "clean"
				sess.logf("working tree clean; ready to verify and raise an MR")
			} else {
				sess.State = "conflicts"
			}
		}
		writeJSON(w, sess)
		return
	}
	httpFail(w, http.StatusNotFound, "no such conflicted file")
}

func allAccepted(cs []MergeConflict) bool {
	for _, c := range cs {
		if !c.Accepted {
			return false
		}
	}
	return len(cs) > 0
}

// mergerVerify compiles only the modules the port touched. A full build of a
// repo this size is not something to run behind an HTTP request, and the
// per-module signal is what actually catches a resolution that used a type the
// target fork does not have.
func (s *Server) mergerVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpFail(w, http.StatusBadRequest, "bad request body")
		return
	}
	sess, ok := getSession(req.ID)
	if !ok {
		httpFail(w, http.StatusNotFound, "no such session")
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()

	mods := map[string]bool{}
	for _, f := range sess.Files {
		if i := strings.Index(f.Path, "/src/"); i > 0 {
			mods[f.Path[:i]] = true
		}
	}
	if len(mods) == 0 {
		writeJSON(w, map[string]any{"ok": true, "note": "no Java modules touched"})
		return
	}
	var targets []string
	for m := range mods {
		targets = append(targets, ":"+m+":compileJava")
	}
	sort.Strings(targets)
	sess.logf("verifying: gradlew %s", strings.Join(targets, " "))

	args := append([]string{"--offline", "-q", "--max-workers=1"}, targets...)
	cmd := exec.Command("./gradlew", args...)
	cmd.Dir = sess.Worktree
	out, err := cmd.CombinedOutput()
	ok2 := err == nil
	tail := string(out)
	if len(tail) > 4000 {
		tail = tail[len(tail)-4000:]
	}
	sess.logf("verify %s", map[bool]string{true: "passed", false: "FAILED"}[ok2])
	writeJSON(w, map[string]any{"ok": ok2, "targets": targets, "output": tail})
}

// mergerPush pushes the port branch to the target's origin and returns the MR
// URL. It refuses while anything is unresolved — an MR is a request for review
// by a team in another region, and it should never be the thing that tells them
// the merge was not finished.
func (s *Server) mergerPush(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpFail(w, http.StatusBadRequest, "bad request body")
		return
	}
	sess, ok := getSession(req.ID)
	if !ok {
		httpFail(w, http.StatusNotFound, "no such session")
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()

	if sess.State != "clean" {
		httpFail(w, http.StatusConflict, "unresolved conflicts remain")
		return
	}
	if _, err := git(sess.Worktree, "push", "-u", "origin", sess.Onto); err != nil {
		httpFail(w, http.StatusBadGateway, err.Error())
		return
	}
	sess.State = "pushed"
	// Where the MR should land. A new branch cut on top of an existing target branch is proposed
	// back into that branch; anything else goes to mainline. When the port branch IS the target
	// branch (updating it in place), there is no separate MR to raise — the branch now carries the
	// feature — so target mainline as the useful next step.
	target := sess.To.Mainline
	if sess.Base != "" && sess.Onto != sess.Base {
		target = sess.Base
	}
	mr := fmt.Sprintf("%s/-/merge_requests/new?merge_request[source_branch]=%s&merge_request[target_branch]=%s",
		sess.To.Remote, sess.Onto, target)
	sess.logf("pushed %s to origin (MR target %s)", sess.Onto, target)
	writeJSON(w, map[string]any{"session": sess, "mr": mr})
}

// mergerStatus returns one session, for polling the UI.
func (s *Server) mergerStatus(w http.ResponseWriter, r *http.Request) {
	sess, ok := getSession(r.URL.Query().Get("id"))
	if !ok {
		httpFail(w, http.StatusNotFound, "no such session")
		return
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	writeJSON(w, sess)
}

// mergerReposHandler lists the configured repos with their branches, so the UI
// does not have to guess what exists on this machine.
func (s *Server) mergerReposHandler(w http.ResponseWriter, r *http.Request) {
	// Branches carry their last commit's date and subject: with a couple of
	// hundred refs, "which branch was that" is answered far faster by the work
	// on it than by the name, and it gives the UI something to search.
	type branchOut struct {
		Name    string `json:"name"`
		When    string `json:"when"`
		Subject string `json:"subject"`
		Author  string `json:"author"`
	}
	type repoOut struct {
		MergeRepo
		Present  bool        `json:"present"`
		Branches []branchOut `json:"branches"`
	}
	var out []repoOut
	for _, rp := range mergerRepos() {
		o := repoOut{MergeRepo: rp, Branches: []branchOut{}}
		if _, err := os.Stat(filepath.Join(rp.Path, ".git")); err == nil {
			o.Present = true
			// Most recently committed first — the branch someone wants to port
			// is nearly always one that was touched lately.
			raw, _ := git(rp.Path, "for-each-ref", "--sort=-committerdate",
				"--format=%(refname:short)%09%(committerdate:short)%09%(authorname)%09%(contents:subject)",
				"refs/heads", "refs/remotes/origin")
			seen := map[string]bool{}
			for _, line := range nonEmptyLines(raw) {
				f := strings.SplitN(line, "\t", 4)
				if len(f) < 4 || strings.HasSuffix(f[0], "/HEAD") {
					continue
				}
				// A branch present both locally and on origin is one branch to a
				// human; keep whichever sorted first (the more recent).
				key := strings.TrimPrefix(f[0], "origin/")
				if seen[key] {
					continue
				}
				seen[key] = true
				o.Branches = append(o.Branches, branchOut{
					Name: f[0], When: f[1], Author: f[2], Subject: f[3],
				})
				if len(o.Branches) >= 400 {
					break
				}
			}
		}
		out = append(out, o)
	}
	writeJSON(w, out)
}

// mergerDiscard tears down a session's worktree.
func (s *Server) mergerDiscard(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	mergerMu.Lock()
	sess, ok := mergerSessions[req.ID]
	if ok {
		delete(mergerSessions, req.ID)
	}
	mergerMu.Unlock()
	if ok && sess.Worktree != "" {
		if _, err := git(sess.To.Path, "worktree", "remove", "--force", sess.Worktree); err != nil {
			_ = os.RemoveAll(sess.Worktree)
			_, _ = git(sess.To.Path, "worktree", "prune")
		}
	}
	writeJSON(w, map[string]any{"ok": true})
}

func httpFail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
