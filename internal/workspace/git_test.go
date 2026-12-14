package workspace

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGitReadPrimitivesUsePorcelainCleanlinessAndRevisionBranch(t *testing.T) {
	repo := testRepo(t)
	git := Git{}
	branch, err := git.CurrentBranch(context.Background(), repo)
	if err != nil || branch != "develop" {
		t.Fatalf("CurrentBranch = %q, %v", branch, err)
	}
	head, err := git.ResolveRevision(context.Background(), repo, "HEAD")
	if err != nil || head == "" {
		t.Fatalf("ResolveRevision = %q, %v", head, err)
	}
	clean, err := git.IsClean(context.Background(), repo)
	if err != nil || !clean {
		t.Fatalf("clean repository = %v, %v", clean, err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pkg", "a.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	clean, err = git.IsClean(context.Background(), repo)
	if err != nil || clean {
		t.Fatalf("tracked dirtiness = %v, %v", clean, err)
	}
	if out := gitCmd(t, repo, "checkout", "--", "."); out != "" {
		t.Fatalf("checkout output = %q", out)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	clean, err = git.IsClean(context.Background(), repo)
	if err != nil || clean {
		t.Fatalf("untracked dirtiness = %v, %v", clean, err)
	}
}

func TestGitWorktreeChecksDoNotRefreshIndexOnDisk(t *testing.T) {
	t.Setenv("GIT_OPTIONAL_LOCKS", "1")
	ctx := context.Background()
	git := Git{}
	checks := map[string]func(*testing.T, string){
		"cleanliness": func(t *testing.T, worktree string) {
			clean, err := git.IsClean(ctx, worktree)
			if err != nil || !clean {
				t.Fatalf("metadata-only change should be clean: clean=%v err=%v", clean, err)
			}
		},
		"observation": func(t *testing.T, worktree string) {
			if err := os.WriteFile(filepath.Join(worktree, "untracked"), []byte("new"), 0o644); err != nil {
				t.Fatal(err)
			}
			obs, err := git.Observe(ctx, worktree, "develop")
			if err != nil || !obs.Dirty || obs.ChangedFiles != 1 || !obs.MergeabilityKnown || !obs.Mergeable {
				t.Fatalf("Observe = %+v, %v; want one untracked file and mergeable branches", obs, err)
			}
		},
	}
	for name, check := range checks {
		t.Run(name, func(t *testing.T) {
			repo := testRepo(t)
			gitCmd(t, repo, "config", "diff.autoRefreshIndex", "true")
			worktree := filepath.Join(t.TempDir(), "ticket")
			gitCmd(t, repo, "worktree", "add", "-b", "ticket", worktree)
			index := strings.TrimSpace(gitCmd(t, worktree, "rev-parse", "--path-format=absolute", "--git-path", "index"))
			before, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			// A stale stat entry makes ordinary status and diff refresh the
			// index even though the tracked file has not changed.
			old := time.Unix(946684800, 0)
			if err := os.Chtimes(filepath.Join(worktree, "pkg", "a.txt"), old, old); err != nil {
				t.Fatal(err)
			}

			check(t, worktree)

			after, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("workspace check rewrote the linked worktree index")
			}
		})
	}
}

func TestRunValidationCommandHandlesBlankCWDAndFailureOutput(t *testing.T) {
	ctx := context.Background()
	out, err := RunValidationCommand(ctx, t.TempDir(), "   ")
	if err != nil || out != "" {
		t.Fatalf("blank validation = %q, %v", out, err)
	}
	cwd := t.TempDir()
	out, err = RunValidationCommand(ctx, cwd, "pwd")
	if err != nil || out != cwd {
		t.Fatalf("validation cwd = %q, %v, want %q", out, err, cwd)
	}
	out, err = RunValidationCommand(ctx, cwd, "printf 'validation failure'; exit 7")
	if err == nil || !strings.Contains(out, "validation failure") {
		t.Fatalf("failure output = %q, %v", out, err)
	}
	var exitErr interface{ ExitCode() int }
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("failure error = %v, want exit 7", err)
	}
}
