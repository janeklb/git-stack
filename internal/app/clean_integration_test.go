package app

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type cleanConfirmationReader func()

func (confirm cleanConfirmationReader) Read(p []byte) (int, error) {
	confirm()
	return strings.NewReader("y\n").Read(p)
}

func TestCleanProtectsCurrentBranchAndCleansOtherBranches(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wantMessage string
		blocked     bool
	}{
		{name: "already dirty", wantMessage: "- skip: current (worktree has local changes"},
		{name: "edited during confirmation", wantMessage: "current -> skipped: worktree has local changes"},
		{name: "ignored file collision", wantMessage: "current -> failed to switch to main before deletion"},
		{name: "active merge", wantMessage: "Git operation is in progress (MERGE_HEAD)", blocked: true},
		{name: "pending restack", wantMessage: "pending restack", blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newTestRepo(t)
			withRepoCwd(t, repo, func() {
				cli := New()
				mustWriteFile(t, filepath.Join(repo, ".gitignore"), "local-cache\n")
				mustGit(t, repo, "add", ".gitignore")
				mustGit(t, repo, "commit", "-m", "ignore local cache")
				mustRunCLI(t, cli, []string{"init"})
				mustRunCLI(t, cli, []string{"new", "other"})
				mustGit(t, repo, "switch", "main")
				mustRunCLI(t, cli, []string{"new", "current"})
				head := strings.TrimSpace(mustGitOutput(t, repo, "rev-parse", "HEAD"))
				mustGit(t, repo, "switch", "main")
				mustWriteFile(t, filepath.Join(repo, "local-cache"), "trunk version\n")
				mustGit(t, repo, "add", "-f", "local-cache")
				mustGit(t, repo, "commit", "-m", "track cache path on trunk")
				mustGit(t, repo, "push", "origin", "main")
				mustGit(t, repo, "switch", "current")

				fakeBin := t.TempDir()
				ghPath := filepath.Join(fakeBin, "gh")
				mustWriteFile(t, ghPath, fmt.Sprintf(`#!/bin/sh
if [ "$1" = "pr" ] && [ "$2" = "list" ] && [ "$3" = "--head" ]; then
  echo '[{"number":42,"baseRefName":"main","headRefOid":"%s","state":"MERGED","mergeCommit":{"oid":"%s"}}]'
  exit 0
fi
exit 1
`, head, head))
				if err := os.Chmod(ghPath, 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

				var output bytes.Buffer
				args := []string{"clean", "--all", "--yes"}
				cli = NewWithIO(nil, &output, &output)
				switch tc.name {
				case "already dirty":
					mustGit(t, repo, "config", "status.showUntrackedFiles", "no")
					mustWriteFile(t, filepath.Join(repo, "notes.txt"), "untracked work\n")
				case "edited during confirmation":
					args = []string{"clean", "--all"}
					cli = NewWithIO(cleanConfirmationReader(func() {
						mustWriteFile(t, filepath.Join(repo, "README.md"), "staged edit\n")
						mustGit(t, repo, "add", "README.md")
						mustWriteFile(t, filepath.Join(repo, "README.md"), "unstaged edit\n")
					}), &output, &output)
				case "ignored file collision":
					mustWriteFile(t, filepath.Join(repo, "local-cache"), "ignored work\n")
				case "active merge":
					mustGit(t, repo, "switch", "-c", "merge-source")
					mustGit(t, repo, "commit", "--allow-empty", "-m", "unchanged tree")
					mustGit(t, repo, "switch", "current")
					mustGit(t, repo, "merge", "--no-ff", "--no-commit", "merge-source")
				case "pending restack":
					err := saveOperation(repo, &RestackOperation{Type: "restack", Mode: "rebase", OriginalBranch: "current", Queue: []string{"other"}, OriginalHeads: map[string]string{"other": head}})
					if err != nil {
						t.Fatal(err)
					}
				}

				code := cli.Run(args, canonicalBinName)
				if (code != 0) != tc.blocked || !strings.Contains(output.String(), tc.wantMessage) {
					t.Fatalf("unexpected clean result: exit=%d\n%s", code, &output)
				}
				branch, err := currentBranch()
				if err != nil || branch != "current" || !localBranchExists("current") {
					t.Fatalf("current branch was not preserved: branch=%q err=%v\n%s", branch, err, &output)
				}
				state, err := loadState(repo)
				if err != nil {
					t.Fatal(err)
				}
				if state.Branches["current"] == nil || (state.Branches["other"] != nil) != tc.blocked || localBranchExists("other") != tc.blocked {
					t.Fatalf("unexpected branch cleanup:\n%s", &output)
				}
				if tc.name == "ignored file collision" {
					data, err := os.ReadFile(filepath.Join(repo, "local-cache"))
					if string(data) != "ignored work\n" || err != nil {
						t.Fatalf("ignored file was not preserved: %q, %v", data, err)
					}
				}
				if tc.name == "edited during confirmation" {
					if got := mustGitOutput(t, repo, "status", "--porcelain"); strings.TrimSpace(got) != "MM README.md" {
						t.Fatalf("staged and unstaged edits were not preserved: %q", got)
					}
				}
			})
		})
	}
}

func TestCleanFetchesMissingPRHeadAfterSquashMerge(t *testing.T) {
	for _, tc := range []struct {
		name       string
		extraLocal bool
		missingRef bool
		wrongHead  bool
		wantSkip   string
	}{
		{name: "ancestor qualifies"},
		{name: "extra local commits preserved", extraLocal: true, wantSkip: "local commits ahead of PR head"},
		{name: "unavailable PR ref preserved", missingRef: true, wantSkip: "PR head commit unavailable locally"},
		{name: "unexpected PR head preserved", wrongHead: true, wantSkip: "PR head commit unavailable locally"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newTestRepo(t)
			mustGit(t, repo, "switch", "-c", "feature")
			mustWriteFile(t, filepath.Join(repo, "feature.txt"), "feature\n")
			mustGit(t, repo, "add", "feature.txt")
			mustGit(t, repo, "commit", "-m", "feature")
			mustGit(t, repo, "push", "-u", "origin", "feature")

			// Another checkout advances main, merges it into the PR, then squash-merges
			// the PR and deletes its branch without the local checkout fetching it.
			other := filepath.Join(t.TempDir(), "other")
			origin := strings.TrimSpace(mustGitOutput(t, repo, "remote", "get-url", "origin"))
			mustGit(t, repo, "clone", origin, other)
			mustGit(t, other, "config", "user.name", "Stack Test")
			mustGit(t, other, "config", "user.email", "stack-test@example.com")
			mustGit(t, other, "config", "commit.gpgsign", "false")
			mustWriteFile(t, filepath.Join(other, "main.txt"), "main update\n")
			mustGit(t, other, "add", "main.txt")
			mustGit(t, other, "commit", "-m", "advance main")
			mustGit(t, other, "switch", "feature")
			mustGit(t, other, "merge", "--no-ff", "main", "-m", "merge main into PR")
			prHead := strings.TrimSpace(mustGitOutput(t, other, "rev-parse", "HEAD"))
			if !tc.missingRef {
				refHead := prHead
				if tc.wrongHead {
					refHead = "main"
				}
				mustGit(t, other, "push", "origin", refHead+":refs/pull/2169/head")
			}
			mustGit(t, other, "switch", "main")
			mustGit(t, other, "merge", "--squash", "feature")
			mustGit(t, other, "commit", "-m", "squash feature")
			mergeCommit := strings.TrimSpace(mustGitOutput(t, other, "rev-parse", "HEAD"))
			mustGit(t, other, "push", "origin", "main", ":feature")

			if tc.extraLocal {
				mustWriteFile(t, filepath.Join(repo, "local.txt"), "unpublished work\n")
				mustGit(t, repo, "add", "local.txt")
				mustGit(t, repo, "commit", "-m", "local work")
			}
			localHead := strings.TrimSpace(mustGitOutput(t, repo, "rev-parse", "feature"))
			fakeBin := t.TempDir()
			ghPath := filepath.Join(fakeBin, "gh")
			mustWriteFile(t, ghPath, fmt.Sprintf(`#!/bin/sh
if [ "$1" = "pr" ] && [ "$2" = "list" ] && [ "$3" = "--head" ] && [ "$4" = "feature" ]; then
  echo '[{"number":2169,"baseRefName":"main","headRefOid":"%s","state":"MERGED","mergeCommit":{"oid":"%s"}}]'
  exit 0
fi
echo "unexpected gh args: $*" >&2
exit 1
`, prHead, mergeCommit))
			if err := os.Chmod(ghPath, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

			withRepoCwd(t, repo, func() {
				if _, err := gitOutput("cat-file", "-e", prHead+"^{commit}"); err == nil {
					t.Fatal("fixture must not have the PR head locally")
				}
				out, code := runCLIAndCapture(t, New(), []string{"clean", "--all", "--untracked", "--yes"})
				if code != 0 {
					t.Fatalf("clean failed: exit=%d\n%s", code, out)
				}
				if tc.wantSkip != "" {
					if !localBranchExists("feature") {
						t.Fatalf("unsafe branch deletion:\n%s", out)
					}
					if got := strings.TrimSpace(mustGitOutput(t, repo, "rev-parse", "feature")); got != localHead {
						t.Fatalf("local branch changed: %s != %s", got, localHead)
					}
					if !strings.Contains(out, "- skip: feature ("+tc.wantSkip+")") {
						t.Fatalf("expected visible skip reason %q, got:\n%s", tc.wantSkip, out)
					}
					return
				}
				if localBranchExists("feature") || !strings.Contains(out, "feature -> deleted local branch") {
					t.Fatalf("expected ancestor branch deleted after fetching PR history:\n%s", out)
				}
			})
		})
	}
}

func TestCleanDefaultsToCurrentStackScope(t *testing.T) {
	repo := newTestRepo(t)
	origin := newBareOrigin(t)

	withRepoCwd(t, repo, func() {
		cli := New()

		mustPointRepoOriginAndTrack(t, repo, origin, "main")
		mustRunCLI(t, cli, []string{"init", "--trunk", "main"})

		mustRunCLI(t, cli, []string{"new", "old-a"})
		mustWriteFile(t, filepath.Join(repo, "old-a.txt"), "old-a\n")
		mustGit(t, repo, "add", "old-a.txt")
		mustGit(t, repo, "commit", "-m", "old a")
		headA, err := gitOutput("rev-parse", "old-a")
		if err != nil {
			t.Fatalf("resolve old-a head: %v", err)
		}
		mustGit(t, repo, "push", "-u", "origin", "old-a")

		mustRunCLI(t, cli, []string{"new", "active-a", "--parent", "old-a"})
		mustWriteFile(t, filepath.Join(repo, "active-a.txt"), "active-a\n")
		mustGit(t, repo, "add", "active-a.txt")
		mustGit(t, repo, "commit", "-m", "active a")

		mustGit(t, repo, "switch", "main")
		mustRunCLI(t, cli, []string{"new", "old-b", "--parent", "main"})
		mustWriteFile(t, filepath.Join(repo, "old-b.txt"), "old-b\n")
		mustGit(t, repo, "add", "old-b.txt")
		mustGit(t, repo, "commit", "-m", "old b")
		headB, err := gitOutput("rev-parse", "old-b")
		if err != nil {
			t.Fatalf("resolve old-b head: %v", err)
		}
		mustGit(t, repo, "push", "-u", "origin", "old-b")

		mustGit(t, repo, "switch", "main")
		mustGit(t, repo, "merge", "--no-ff", "old-a", "-m", "merge old-a")
		mergeA, err := gitOutput("rev-parse", "HEAD")
		if err != nil {
			t.Fatalf("resolve old-a merge commit: %v", err)
		}
		mustGit(t, repo, "merge", "--no-ff", "old-b", "-m", "merge old-b")
		mergeB, err := gitOutput("rev-parse", "HEAD")
		if err != nil {
			t.Fatalf("resolve old-b merge commit: %v", err)
		}
		mustGit(t, repo, "push", "origin", "main")
		mustGit(t, repo, "push", "origin", ":old-a")
		mustGit(t, repo, "push", "origin", ":old-b")
		mustGit(t, repo, "switch", "active-a")
		mustWriteFile(t, filepath.Join(repo, "active-a.txt"), "work in progress\n")

		fakeBin := t.TempDir()
		ghPath := filepath.Join(fakeBin, "gh")
		mustWriteFile(t, ghPath, "#!/bin/sh\nif [ \"$1\" = \"pr\" ] && [ \"$2\" = \"list\" ] && [ \"$3\" = \"--head\" ]; then\n  if [ \"$4\" = \"old-a\" ]; then\n    cat <<'EOF'\n[{\"number\":21,\"url\":\"https://example.invalid/pr/21\",\"baseRefName\":\"main\",\"headRefOid\":\""+strings.TrimSpace(headA)+"\",\"state\":\"MERGED\",\"mergeCommit\":{\"oid\":\""+strings.TrimSpace(mergeA)+"\"}}]\nEOF\n    exit 0\n  fi\n  if [ \"$4\" = \"old-b\" ]; then\n    cat <<'EOF'\n[{\"number\":22,\"url\":\"https://example.invalid/pr/22\",\"baseRefName\":\"main\",\"headRefOid\":\""+strings.TrimSpace(headB)+"\",\"state\":\"MERGED\",\"mergeCommit\":{\"oid\":\""+strings.TrimSpace(mergeB)+"\"}}]\nEOF\n    exit 0\n  fi\n  echo '[]'\n  exit 0\nfi\necho \"unexpected gh args: $*\" >&2\nexit 1\n")
		if err := os.Chmod(ghPath, 0o755); err != nil {
			t.Fatalf("chmod fake gh: %v", err)
		}
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		out, code := runCLIAndCapture(t, cli, []string{"clean", "--yes"})
		if code != 0 {
			t.Fatalf("clean failed: exit=%d\n%s", code, out)
		}
		if !strings.Contains(out, "old-a -> deleted local branch") {
			t.Fatalf("expected old-a clean output, got:\n%s", out)
		}
		if strings.Contains(out, "old-b -> deleted local branch") {
			t.Fatalf("did not expect unrelated stack clean output, got:\n%s", out)
		}
		if branchExists("old-a") {
			t.Fatalf("expected old-a to be removed")
		}
		if !branchExists("old-b") {
			t.Fatalf("expected old-b to remain outside current stack scope")
		}
		if got := mustGitOutput(t, repo, "status", "--porcelain"); got != " M active-a.txt\n" {
			t.Fatalf("expected active-a's local edit to remain, got %q", got)
		}

		state, err := loadState(repo)
		if err != nil {
			t.Fatalf("load state: %v", err)
		}
		if _, ok := state.Branches["old-a"]; ok {
			t.Fatalf("expected old-a removed from stack state")
		}
		if _, ok := state.Branches["old-b"]; !ok {
			t.Fatalf("expected old-b to remain tracked outside current stack scope")
		}
		if got := state.Branches["active-a"].Parent; got != "main" {
			t.Fatalf("expected active-a reparented to main, got %q", got)
		}
	})
}

func TestCleanUntrackedIncludesGlobalUntrackedBranches(t *testing.T) {
	repo := newTestRepo(t)
	origin := newBareOrigin(t)

	withRepoCwd(t, repo, func() {
		cli := New()

		mustPointRepoOriginAndTrack(t, repo, origin, "main")
		mustRunCLI(t, cli, []string{"init", "--trunk", "main"})

		mustRunCLI(t, cli, []string{"new", "tracked-a"})
		mustWriteFile(t, filepath.Join(repo, "tracked-a.txt"), "tracked-a\n")
		mustGit(t, repo, "add", "tracked-a.txt")
		mustGit(t, repo, "commit", "-m", "tracked a")
		headA, err := gitOutput("rev-parse", "tracked-a")
		if err != nil {
			t.Fatalf("resolve tracked-a head: %v", err)
		}
		mustGit(t, repo, "push", "-u", "origin", "tracked-a")

		mustRunCLI(t, cli, []string{"new", "active-child", "--parent", "tracked-a"})
		mustWriteFile(t, filepath.Join(repo, "active-child.txt"), "active-child\n")
		mustGit(t, repo, "add", "active-child.txt")
		mustGit(t, repo, "commit", "-m", "active child")

		mustGit(t, repo, "switch", "main")
		mustRunCLI(t, cli, []string{"new", "tracked-b", "--parent", "main"})
		mustWriteFile(t, filepath.Join(repo, "tracked-b.txt"), "tracked-b\n")
		mustGit(t, repo, "add", "tracked-b.txt")
		mustGit(t, repo, "commit", "-m", "tracked b")
		headB, err := gitOutput("rev-parse", "tracked-b")
		if err != nil {
			t.Fatalf("resolve tracked-b head: %v", err)
		}
		mustGit(t, repo, "push", "-u", "origin", "tracked-b")

		mustGit(t, repo, "switch", "main")
		mustGit(t, repo, "switch", "-c", "untracked-old")
		mustWriteFile(t, filepath.Join(repo, "untracked-old.txt"), "untracked-old\n")
		mustGit(t, repo, "add", "untracked-old.txt")
		mustGit(t, repo, "commit", "-m", "untracked old")
		headUntracked, err := gitOutput("rev-parse", "untracked-old")
		if err != nil {
			t.Fatalf("resolve untracked-old head: %v", err)
		}

		mustGit(t, repo, "switch", "main")
		mustGit(t, repo, "merge", "--no-ff", "tracked-a", "-m", "merge tracked-a")
		mergeA, err := gitOutput("rev-parse", "HEAD")
		if err != nil {
			t.Fatalf("resolve tracked-a merge commit: %v", err)
		}
		mustGit(t, repo, "merge", "--no-ff", "tracked-b", "-m", "merge tracked-b")
		mergeB, err := gitOutput("rev-parse", "HEAD")
		if err != nil {
			t.Fatalf("resolve tracked-b merge commit: %v", err)
		}
		mustGit(t, repo, "merge", "--no-ff", "untracked-old", "-m", "merge untracked-old")
		mergeUntracked, err := gitOutput("rev-parse", "HEAD")
		if err != nil {
			t.Fatalf("resolve untracked-old merge commit: %v", err)
		}
		mustGit(t, repo, "push", "origin", "main")
		mustGit(t, repo, "push", "origin", ":tracked-a")
		mustGit(t, repo, "push", "origin", ":tracked-b")
		mustGit(t, repo, "switch", "active-child")

		fakeBin := t.TempDir()
		ghPath := filepath.Join(fakeBin, "gh")
		mustWriteFile(t, ghPath, "#!/bin/sh\nif [ \"$1\" = \"pr\" ] && [ \"$2\" = \"list\" ] && [ \"$3\" = \"--head\" ]; then\n  if [ \"$4\" = \"tracked-a\" ]; then\n    cat <<'EOF'\n[{\"number\":31,\"url\":\"https://example.invalid/pr/31\",\"baseRefName\":\"main\",\"headRefOid\":\""+strings.TrimSpace(headA)+"\",\"state\":\"MERGED\",\"mergeCommit\":{\"oid\":\""+strings.TrimSpace(mergeA)+"\"}}]\nEOF\n    exit 0\n  fi\n  if [ \"$4\" = \"tracked-b\" ]; then\n    cat <<'EOF'\n[{\"number\":32,\"url\":\"https://example.invalid/pr/32\",\"baseRefName\":\"main\",\"headRefOid\":\""+strings.TrimSpace(headB)+"\",\"state\":\"MERGED\",\"mergeCommit\":{\"oid\":\""+strings.TrimSpace(mergeB)+"\"}}]\nEOF\n    exit 0\n  fi\n  if [ \"$4\" = \"untracked-old\" ]; then\n    cat <<'EOF'\n[{\"number\":33,\"url\":\"https://example.invalid/pr/33\",\"baseRefName\":\"main\",\"headRefOid\":\""+strings.TrimSpace(headUntracked)+"\",\"state\":\"MERGED\",\"mergeCommit\":{\"oid\":\""+strings.TrimSpace(mergeUntracked)+"\"}}]\nEOF\n    exit 0\n  fi\n  echo '[]'\n  exit 0\nfi\necho \"unexpected gh args: $*\" >&2\nexit 1\n")
		if err := os.Chmod(ghPath, 0o755); err != nil {
			t.Fatalf("chmod fake gh: %v", err)
		}
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		out, code := runCLIAndCapture(t, cli, []string{"clean", "--yes", "--untracked"})
		if code != 0 {
			t.Fatalf("clean failed: exit=%d\n%s", code, out)
		}
		if !strings.Contains(out, "tracked-a -> deleted local branch") {
			t.Fatalf("expected tracked-a clean output, got:\n%s", out)
		}
		if strings.Contains(out, "tracked-b -> deleted local branch") {
			t.Fatalf("did not expect unrelated tracked stack clean output, got:\n%s", out)
		}
		if !strings.Contains(out, "untracked-old -> deleted local branch") {
			t.Fatalf("expected global untracked clean output, got:\n%s", out)
		}
	})
}

func TestCleanWithoutInitializedStateFailsWithoutUntracked(t *testing.T) {
	t.Parallel()
	repo := newTestRepo(t)

	out, code := runCLIInRepoAndCapture(t, repo, []string{"clean"})
	if code == 0 {
		t.Fatalf("expected clean to fail without initialized tracked state, output:\n%s", out)
	}
	if !strings.Contains(out, "clean requires initialized stack state") {
		t.Fatalf("expected initialized state error, got:\n%s", out)
	}
}

func TestCleanWithoutInitializedStateAllowsUntrackedMode(t *testing.T) {
	t.Parallel()
	repo := newTestRepo(t)

	out, code := runCLIInRepoAndCapture(t, repo, []string{"clean", "--untracked"})
	if code != 0 {
		t.Fatalf("clean --untracked failed: exit=%d\n%s", code, out)
	}
	if !strings.Contains(out, "initialized stack state") {
		t.Fatalf("expected auto-bootstrap output, got:\n%s", out)
	}
	if !strings.Contains(out, "clean: nothing to do") {
		t.Fatalf("expected noop clean output, got:\n%s", out)
	}
	if _, err := loadState(repo); err != nil {
		t.Fatalf("expected state file to be persisted, got: %v", err)
	}
}

func TestCleanPrunesTrackedStateWhenBranchRefIsMissing(t *testing.T) {
	repo := newTestRepo(t)
	origin := newBareOrigin(t)

	withRepoCwd(t, repo, func() {
		cli := New()

		mustPointRepoOriginAndTrack(t, repo, origin, "main")
		mustRunCLI(t, cli, []string{"init", "--trunk", "main"})

		state, err := loadState(repo)
		if err != nil {
			t.Fatalf("load state: %v", err)
		}
		state.Branches["ghost"] = &BranchRef{Parent: "main"}
		if err := saveState(repo, state); err != nil {
			t.Fatalf("save state: %v", err)
		}

		out, code := runCLIAndCapture(t, cli, []string{"clean", "--yes"})
		if code != 0 {
			t.Fatalf("clean failed: exit=%d\n%s", code, out)
		}
		if !strings.Contains(out, "ghost -> pruned missing tracked branch from stack state") {
			t.Fatalf("expected ghost branch prune output, got:\n%s", out)
		}

		stateAfter, err := loadState(repo)
		if err != nil {
			t.Fatalf("load state after clean: %v", err)
		}
		if _, ok := stateAfter.Branches["ghost"]; ok {
			t.Fatalf("expected ghost branch removed from stack state")
		}
	})
}

func TestCleanPrunesMissingTrackedStateWithClosedPR(t *testing.T) {
	repo := newTestRepo(t)
	origin := newBareOrigin(t)

	withRepoCwd(t, repo, func() {
		cli := New()

		mustPointRepoOriginAndTrack(t, repo, origin, "main")
		mustRunCLI(t, cli, []string{"init", "--trunk", "main"})

		state, err := loadState(repo)
		if err != nil {
			t.Fatalf("load state: %v", err)
		}
		state.Branches["ghost"] = &BranchRef{Parent: "main", PR: &PRMeta{Number: 42, Base: "main"}}
		if err := saveState(repo, state); err != nil {
			t.Fatalf("save state: %v", err)
		}

		fakeBin := t.TempDir()
		ghPath := filepath.Join(fakeBin, "gh")
		mustWriteFile(t, ghPath, "#!/bin/sh\nif [ \"$1\" = \"pr\" ] && [ \"$2\" = \"view\" ] && [ \"$3\" = \"42\" ]; then\n  cat <<'EOF'\n{\"number\":42,\"url\":\"https://example.invalid/pr/42\",\"baseRefName\":\"main\",\"state\":\"CLOSED\"}\nEOF\n  exit 0\nfi\necho \"unexpected gh args: $*\" >&2\nexit 1\n")
		if err := os.Chmod(ghPath, 0o755); err != nil {
			t.Fatalf("chmod fake gh: %v", err)
		}
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		out, code := runCLIAndCapture(t, cli, []string{"clean", "--yes"})
		if code != 0 {
			t.Fatalf("clean failed: exit=%d\n%s", code, out)
		}
		if !strings.Contains(out, "ghost -> pruned stale tracked branch from stack state (closed PR #42)") {
			t.Fatalf("expected closed-PR stale prune output, got:\n%s", out)
		}

		stateAfter, err := loadState(repo)
		if err != nil {
			t.Fatalf("load state after clean: %v", err)
		}
		if _, ok := stateAfter.Branches["ghost"]; ok {
			t.Fatalf("expected ghost branch removed from stack state")
		}
	})
}
