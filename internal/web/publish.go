package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/buildytech/control-plane/internal/store"
)

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)

func (s *Server) publishedDir(slug string) string {
	return filepath.Join(s.cfg.DataDir, "published", slug)
}

// published serves a published static build at /p/<slug>/ (approved workspaces only; SPA fallback to index.html).
func (s *Server) published(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/p/")
	slug, file, found := strings.Cut(rest, "/")
	if !slugRe.MatchString(slug) {
		http.NotFound(w, r)
		return
	}
	if !found {
		http.Redirect(w, r, "/p/"+slug+"/", http.StatusMovedPermanently)
		return
	}
	pr, err := s.app.FindFirstRecordByFilter(store.Projects, "published_slug = {:s}", dbx.Params{"s": slug})
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if ws, err := s.app.FindRecordById(store.Workspaces, pr.GetString("workspace")); err != nil || ws.GetString("status") != "active" {
		http.NotFound(w, r)
		return
	}
	root := s.publishedDir(slug)
	clean := path.Clean("/" + file)
	full := filepath.Join(root, filepath.FromSlash(clean))
	if st, err := os.Stat(full); err != nil || st.IsDir() {
		if st != nil && st.IsDir() {
			if _, err := os.Stat(filepath.Join(full, "index.html")); err == nil {
				full = filepath.Join(full, "index.html")
			} else {
				full = filepath.Join(root, "index.html")
			}
		} else {
			full = filepath.Join(root, "index.html")
		}
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
	http.ServeFile(w, r, full)
}

// projectDir finds the cell's folder of a project in the cell's state file (process driver: the cell is on this machine).
func (s *Server) projectDir(c *core.Record, cellProjectID string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(c.GetString("data_dir"), "data", "state", "state.json"))
	if err != nil {
		return "", err
	}
	var st struct {
		Projects []struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return "", err
	}
	for _, p := range st.Projects {
		if p.ID == cellProjectID && p.Path != "" {
			return p.Path, nil
		}
	}
	return "", fmt.Errorf("project %s not found in the cell", cellProjectID)
}

// publish builds a Vite project into a static site served at /p/<slug>/. The build runs on a copy of the project
// (without node_modules), with the base path set, under a time limit.
func (s *Server) publish(ctx context.Context, ws, pr *core.Record) (string, error) {
	if s.cfg.Driver.Name() != "process" {
		return "", fmt.Errorf("publishing needs the process driver in this version")
	}
	switch pr.GetString("template") {
	case "svelte", "react":
	default:
		return "", fmt.Errorf("only Vite projects (svelte, react) publish as static sites; a Go templ project runs as a server")
	}
	c, err := s.wake(ctx, ws)
	if err != nil {
		return "", err
	}
	src, err := s.projectDir(c, pr.GetString("cell_project_id"))
	if err != nil {
		return "", err
	}
	slug := pr.GetString("published_slug")
	if slug == "" {
		slug = strings.Trim(s.cfg.SlugPrefix+"-"+strings.ToLower(pr.Id), "-")
	}
	work := filepath.Join(s.cfg.DataDir, "publish-work", slug)
	_ = os.RemoveAll(work)
	if err := copyTree(src, work); err != nil {
		return "", err
	}
	out := s.publishedDir(slug) + ".new"
	_ = os.RemoveAll(out)
	ctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
	defer cancel()
	env := append(os.Environ(), "HOME="+filepath.Join(s.cfg.DataDir, "publish-home"), "CI=1")
	for _, step := range [][]string{
		{"bun", "install", "--frozen-lockfile"},
		{"bunx", "--bun", "vite", "build", "--base", "/p/" + slug + "/", "--outDir", out, "--emptyOutDir"},
	} {
		cmd := exec.CommandContext(ctx, step[0], step[1:]...)
		cmd.Dir, cmd.Env = work, env
		if b, err := cmd.CombinedOutput(); err != nil {
			if step[1] == "install" { // a lockfile drift is not fatal for a preview build
				cmd = exec.CommandContext(ctx, "bun", "install")
				cmd.Dir, cmd.Env = work, env
				if b2, err2 := cmd.CombinedOutput(); err2 == nil {
					continue
				} else {
					b = b2
				}
			}
			return "", fmt.Errorf("%s: %v: %s", strings.Join(step[:2], " "), err, tail(string(b), 600))
		}
	}
	_ = os.RemoveAll(s.publishedDir(slug))
	if err := os.Rename(out, s.publishedDir(slug)); err != nil {
		return "", err
	}
	_ = os.RemoveAll(work)
	pr.Set("published_slug", slug)
	pr.Set("published_at", store.Now())
	if err := s.app.Save(pr); err != nil {
		return "", err
	}
	return slug, nil
}

func tail(s string, n int) string {
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git" || d.Name() == "dist") && rel != "." {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
}
