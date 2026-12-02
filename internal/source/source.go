// Package source holds connectors. A connector returns the full current set of docs for one source;
// kb.Service.Sync diffs it against the store, so connectors stay stateless.
package source

import (
	"context"
	"encoding/base64"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Kouzi99/trimrag/internal/kb"
)

var textExt = map[string]bool{".md": true, ".markdown": true, ".txt": true}
var skipDir = map[string]bool{".git": true, "node_modules": true, "vendor": true, ".obsidian": true}

// Dir reads text/markdown files under root. With fromTopDir the first path segment is the principal
// (root/dev/a.md -> "dev"); otherwise every doc gets the fixed principals.
func Dir(root string, fromTopDir bool, fixed []string) ([]kb.Doc, error) {
	var docs []kb.Doc
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDir[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		// only regular files: a symlink (e.g. in a cloned repo) could point at secrets outside the source
		if !d.Type().IsRegular() || !textExt[strings.ToLower(filepath.Ext(p))] {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		principals := fixed
		if fromTopDir {
			top, _, ok := strings.Cut(rel, "/")
			if !ok {
				return nil // files directly in root have no principal: skipped, never public by accident
			}
			principals = []string{top}
		}
		if len(principals) == 0 {
			return fmt.Errorf("%s: no principals configured", rel)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		docs = append(docs, kb.Doc{Path: rel, Title: title(string(b), rel), Text: string(b), Principals: principals})
		return nil
	})
	return docs, err
}

// Git clones or fast-forwards a repo into cacheDir and reads it like Dir with fixed principals.
// token (optional) is sent as HTTP basic auth, which GitHub/GitLab/Gitea accept for HTTPS clones.
func Git(ctx context.Context, url, branch, cacheDir, token string, fixed []string) ([]kb.Doc, error) {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if token != "" { // via env, not argv: argv is visible to every user in the process list
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basic)
	}
	run := func(a ...string) error {
		cmd := exec.CommandContext(ctx, "git", a...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", a[0], err, out)
		}
		return nil
	}
	if _, err := os.Stat(filepath.Join(cacheDir, ".git")); err == nil {
		if err := run("-C", cacheDir, "pull", "--ff-only", "-q"); err != nil {
			return nil, err
		}
	} else {
		a := []string{"clone", "-q", "--depth", "1"}
		if branch != "" {
			a = append(a, "--branch", branch)
		}
		if err := run(append(a, url, cacheDir)...); err != nil {
			return nil, err
		}
	}
	return Dir(cacheDir, false, fixed)
}

func title(text, path string) string {
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "# ") {
			return strings.TrimSpace(l[2:])
		}
	}
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}
