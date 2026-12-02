package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func write(t *testing.T, root, rel, body string) {
	p := filepath.Join(root, rel)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDirTopDir(t *testing.T) {
	root := t.TempDir()
	write(t, root, "dev/a.md", "# Alpha\ntext")
	write(t, root, "sales/b.txt", "plain")
	write(t, root, "loose.md", "no principal, must be skipped")
	write(t, root, "dev/img.png", "x")
	write(t, root, ".obsidian/x.md", "config")
	docs, err := Dir(root, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 2 {
		t.Fatalf("want 2 docs, got %+v", docs)
	}
	for _, d := range docs {
		switch d.Path {
		case "dev/a.md":
			if d.Title != "Alpha" || !slices.Equal(d.Principals, []string{"dev"}) {
				t.Fatalf("%+v", d)
			}
		case "sales/b.txt":
			if d.Title != "b" || !slices.Equal(d.Principals, []string{"sales"}) {
				t.Fatalf("%+v", d)
			}
		default:
			t.Fatalf("unexpected %s", d.Path)
		}
	}
}

func TestDirNeedsPrincipals(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a.md", "x")
	if _, err := Dir(root, false, nil); err == nil {
		t.Fatal("docs without principals must be an error, not public")
	}
}

func TestGitCloneAndPull(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	git := func(a ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@t"}, a...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	git("init", "-q", "-b", "main")
	write(t, repo, "README.md", "# Readme\nv1")
	git("add", ".")
	git("commit", "-qm", "1")
	cache := filepath.Join(t.TempDir(), "c")
	docs, err := Git(context.Background(), "file://"+repo, "", cache, "", []string{"all"})
	if err != nil || len(docs) != 1 || docs[0].Title != "Readme" {
		t.Fatalf("clone: %+v %v", docs, err)
	}
	write(t, repo, "docs/guide.md", "# Guide")
	git("add", ".")
	git("commit", "-qm", "2")
	docs, err = Git(context.Background(), "file://"+repo, "", cache, "", []string{"all"})
	if err != nil || len(docs) != 2 {
		t.Fatalf("pull: %+v %v", docs, err)
	}
}

func TestDirSkipsSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.md")
	os.WriteFile(outside, []byte("TOP SECRET"), 0o644)
	write(t, root, "all/ok.md", "fine")
	if err := os.Symlink(outside, filepath.Join(root, "all", "leak.md")); err != nil {
		t.Skip(err)
	}
	docs, err := Dir(root, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range docs {
		if d.Path == "all/leak.md" {
			t.Fatal("symlink pointing outside the source was indexed")
		}
	}
}
