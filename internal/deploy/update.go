package deploy

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// semver parses vX.Y.Z[-pre] into comparable parts.
func semver(v string) (n [3]int, pre string, ok bool) {
	v, ok = strings.CutPrefix(v, "v")
	if !ok {
		return n, "", false
	}
	v, pre, _ = strings.Cut(v, "-")
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return n, "", false
	}
	for i, p := range parts {
		x, err := strconv.Atoi(p)
		if err != nil || x < 0 {
			return n, "", false
		}
		n[i] = x
	}
	return n, pre, true
}

// Newer reports whether a is a newer version than b (a release beats its pre-releases).
func Newer(a, b string) bool {
	na, pa, ok1 := semver(a)
	nb, pb, ok2 := semver(b)
	if !ok1 || !ok2 {
		return false
	}
	for i := range na {
		if na[i] != nb[i] {
			return na[i] > nb[i]
		}
	}
	switch {
	case pa == pb:
		return false
	case pa == "":
		return true
	case pb == "":
		return false
	}
	return pa > pb
}

// LatestIn picks the newest release of a channel: stable takes releases only, edge takes pre-releases too.
func LatestIn(rs []Release, channel string) (Release, bool) {
	var best Release
	found := false
	for _, r := range rs {
		if r.Draft || (r.Prerelease && channel != "edge") {
			continue
		}
		if _, _, ok := semver(r.Tag); !ok {
			continue
		}
		if !found || Newer(r.Tag, best.Tag) {
			best, found = r, true
		}
	}
	return best, found
}

// UpdateMain is `control-plane update check --current vX.Y.Z [--channel stable|edge]`: it prints whether a newer
// release exists (and adds it to the GitHub job summary). It exits 0 either way; --fail-on-update exits 3.
func UpdateMain(args []string, out io.Writer) error {
	if len(args) == 0 || args[0] != "check" {
		return errors.New("usage: control-plane update check --current vX.Y.Z [--channel stable|edge]")
	}
	fs := flag.NewFlagSet("update check", flag.ContinueOnError)
	cur := fs.String("current", "", "the deployed version (the template's VERSION file)")
	channel := fs.String("channel", "stable", "stable or edge")
	repo := fs.String("repo", "buildytech/control-plane", "release repository")
	failOn := fs.Bool("fail-on-update", false, "exit 3 when an update exists")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if _, _, ok := semver(*cur); !ok {
		return fmt.Errorf("--current: vX.Y.Z, not %q", *cur)
	}
	if *channel == "canary" { // the old name of edge
		*channel = "edge"
	}
	if *channel != "stable" && *channel != "edge" {
		return errors.New("--channel: stable or edge")
	}
	o := Options{Repo: *repo, HTTP: &http.Client{Timeout: time.Minute}}
	raw, err := o.get("https://api.github.com/repos/" + *repo + "/releases?per_page=50")
	if err != nil {
		return err
	}
	var rs []Release
	if err := json.Unmarshal(raw, &rs); err != nil {
		return err
	}
	best, ok := LatestIn(rs, *channel)
	msg := fmt.Sprintf("control-plane %s is the newest %s release", *cur, *channel)
	newer := ok && Newer(best.Tag, *cur)
	if newer {
		msg = fmt.Sprintf("update available: control-plane %s (%s channel, published %s); deployed %s. Set VERSION to %s and run the deploy workflow; release notes: https://github.com/%s/releases/tag/%s",
			best.Tag, *channel, best.Published.Format("2006-01-02"), *cur, best.Tag, *repo, best.Tag)
	}
	fmt.Fprintln(out, msg)
	if f := os.Getenv("GITHUB_STEP_SUMMARY"); f != "" {
		if fh, err := os.OpenFile(f, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644); err == nil {
			fmt.Fprintln(fh, msg)
			fh.Close()
		}
	}
	if newer && *failOn {
		os.Exit(3)
	}
	return nil
}

// HealthMain is `control-plane health --url U --timeout D`: wait until U answers 200 with "ok":true.
func HealthMain(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	u := fs.String("url", "http://127.0.0.1:8090/_cp/healthz", "health URL")
	timeout := fs.Duration("timeout", 60*time.Second, "how long to wait")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(*timeout)
	var last string
	for {
		res, err := c.Get(*u)
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			res.Body.Close()
			var h struct {
				OK bool `json:"ok"`
			}
			if res.StatusCode == http.StatusOK && json.Unmarshal(body, &h) == nil && h.OK {
				fmt.Fprintf(out, "healthy: %s\n", strings.TrimSpace(string(body)))
				return nil
			}
			last = res.Status
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not healthy after %s: %s", *timeout, last)
		}
		time.Sleep(time.Second)
	}
}
