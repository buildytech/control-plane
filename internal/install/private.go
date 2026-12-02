package install

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/buildytech/control-plane/internal/edition"
)

// Private editions (private-server, private-browser) run vibechat-server alone, with no control plane. `install`
// still does the two things that must not be left to hand work:
//
//  1. `vibechat-server edition apply` (the edition's runtimes, providers and default agent into the server's contour);
//  2. the Cursor key: a CURSOR_API_KEY in the server env file (or in the job's environment) is stored into the server's
//     secrets file with `vibechat-server set-key` (the key goes over stdin, never argv, log or output) and is removed
//     from the env file, so the running server's environment does not carry it. The server never reads the key from
//     its environment while it runs; the file is the only place.
//
// The cursor-sdk-bridge ships inside the vibechat-server package (the .deb has it next to the binary): install.sh
// installs that package for private editions, and the install checks the bridge is really there.

// PrivateOptions are the inputs of a private install.
type PrivateOptions struct {
	Edition     *edition.Edition
	EditionFile string
	Prefix      string
	// ServerBin is the vibechat-server executable (a name on PATH or a path); DataDir its data folder ("" = its default).
	ServerBin, DataDir string
	// EnvFile holds the operator's values (CURSOR_API_KEY and the provider keys); "" = <prefix>/vibechat-server.env.
	EnvFile string
	Apply   bool
	// RunAs runs the server commands as this user through runuser (root installs: the .deb's service user "vibechat",
	// so contour.json and the key file belong to the user the server runs as).
	RunAs  string
	Getenv func(string) string
	Out    io.Writer
	// Run runs the server binary (a test seam): args, stdin and extra environment; it returns the combined stderr text.
	Run func(bin string, args []string, stdin io.Reader, env []string) (string, error)
	// LookPath finds the server binary (a test seam).
	LookPath func(string) (string, error)
}

// ServerEnvFile is the template of the private server's env file: names only, no values.
func ServerEnvFile(ed *edition.Edition) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# vibechat-server environment for edition %s (%s). Fill the values; never commit this file.\n", ed.Edition, ed.Profile)
	b.WriteString("# Load it from the service (EnvironmentFile=) so the model provider keys reach the server.\n")
	seen := map[string]bool{}
	for _, p := range ed.Providers {
		if !seen[p.KeyEnv] {
			seen[p.KeyEnv] = true
			fmt.Fprintf(&b, "%s=\n", p.KeyEnv)
		}
	}
	if k := ed.CursorSDKKey(); k != "" {
		fmt.Fprintf(&b, "\n# Cursor key: `control-plane install --apply` stores it into the server's secrets file (vibechat-server\n"+
			"# set-key) and removes this line's value, so the server's environment does not keep it.\n%s=\n", k)
	}
	return b.String()
}

// DeliverCursorKey finds the Cursor key (the env file first, then the job's environment), hands it to store, and
// removes it from the env file. It reports whether a key was delivered. The value is never printed or returned.
func DeliverCursorKey(name, envFile string, getenv func(string) string, store func(key string) error) (bool, error) {
	var raw []byte
	if b, err := os.ReadFile(envFile); err == nil {
		raw = b
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	key, lines := "", []string{}
	if len(raw) > 0 {
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			trim := strings.TrimSpace(line)
			if v, ok := strings.CutPrefix(trim, name+"="); ok {
				if key == "" {
					key = strings.Trim(strings.TrimSpace(v), `"'`)
				}
				lines = append(lines, name+"=")
				continue
			}
			lines = append(lines, line)
		}
	}
	if key == "" && getenv != nil {
		key = strings.TrimSpace(getenv(name))
	}
	if key == "" {
		return false, nil
	}
	if err := store(key); err != nil {
		return false, err
	}
	if len(raw) > 0 {
		out := strings.Join(lines, "\n")
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		if err := writeAtomic(envFile, []byte(out)); err != nil {
			return true, fmt.Errorf("the key is stored, but %s still holds it and could not be rewritten: %w", envFile, err)
		}
	}
	return true, nil
}

func writeAtomic(path string, data []byte) error {
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func defaultRun(bin string, args []string, stdin io.Reader, env []string) (string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = stdin
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	return buf.String(), err
}

// BridgeBeside is the directory of a cursor-sdk-bridge next to the server binary ("" when there is none): the same
// places the server looks (VIBECHAT_BRIDGE_DIR, <exe dir>/bridge, <exe dir>/../lib/vibechat/bridge).
func BridgeBeside(exe string, getenv func(string) string) string {
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	dir := filepath.Dir(exe)
	var cands []string
	if getenv != nil {
		if d := getenv("VIBECHAT_BRIDGE_DIR"); d != "" {
			cands = append(cands, d)
		}
	}
	cands = append(cands, filepath.Join(dir, "bridge"), filepath.Join(dir, "..", "lib", "vibechat", "bridge"))
	for _, c := range cands {
		if st, err := os.Stat(filepath.Join(c, "manifest.json")); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// Private lays out a private edition's install: the env file template, and with Apply the edition on the server, the
// Cursor key into the secrets file, and a check that the bridge is there.
func Private(o PrivateOptions) error {
	ed, out := o.Edition, o.Out
	if o.Run == nil {
		o.Run = defaultRun
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.ServerBin == "" {
		o.ServerBin = "vibechat-server"
	}
	envFile := o.EnvFile
	if envFile == "" {
		envFile = filepath.Join(o.Prefix, "vibechat-server.env")
	}
	cursor := ed.CursorSDKKey()
	if !o.Apply {
		fmt.Fprintf(out, "edition %s is %s: no control plane needed.\nOn the server: vibechat-server edition apply %s\n", ed.Edition, ed.Profile, o.EditionFile)
		if ed.Profile == "private-browser" {
			fmt.Fprintln(out, "Then run vibechat-server serve --allowed-host <your domain> --browser-login behind your TLS reverse proxy.")
		}
		if cursor != "" {
			fmt.Fprintf(out, "Cursor key: put %s= in %s and run `control-plane install --edition %s --apply` on the server (it stores the key with vibechat-server set-key and removes it from the file), or paste it in Studio Settings, Models and keys. The server never reads %s from its environment.\n", cursor, envFile, o.EditionFile, cursor)
			fmt.Fprintln(out, "The cursor-sdk-bridge ships in the vibechat-server package (.deb); `sh install.sh` installs it for private editions.")
		}
		return nil
	}
	bin, err := o.LookPath(o.ServerBin)
	if err != nil {
		return fmt.Errorf("vibechat-server not found (%s): install its package first (sh install.sh installs it for private editions)", o.ServerBin)
	}
	var env []string
	if o.DataDir != "" {
		env = append(env, "VIBECHAT_DATA_DIR="+o.DataDir)
	}
	base := o.Run
	if o.RunAs != "" {
		// runuser -u USER -- env VAR=... server args: the environment is set inside, whatever runuser keeps.
		inner := base
		base = func(b string, args []string, stdin io.Reader, e []string) (string, error) {
			cmd := append(append([]string{"-u", o.RunAs, "--", "env"}, e...), b)
			return inner("runuser", append(cmd, args...), stdin, nil)
		}
	}
	o.Run = base
	if msg, err := o.Run(bin, []string{"edition", "apply", o.EditionFile}, nil, env); err != nil {
		return fmt.Errorf("vibechat-server edition apply: %v: %s", err, strings.TrimSpace(msg))
	} else if s := strings.TrimSpace(msg); s != "" {
		fmt.Fprintln(out, s)
	}
	if _, err := os.Stat(envFile); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(envFile), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(envFile, []byte(ServerEnvFile(ed)), 0o600); err != nil {
			return err
		}
		fmt.Fprintf(out, "wrote %s (names only, mode 0600)\n", envFile)
	}
	if cursor == "" {
		return nil
	}
	delivered, err := DeliverCursorKey(cursor, envFile, o.Getenv, func(key string) error {
		msg, err := o.Run(bin, []string{"set-key"}, strings.NewReader(key+"\n"), env)
		if err != nil {
			return fmt.Errorf("vibechat-server set-key: %v: %s", err, strings.TrimSpace(strings.ReplaceAll(msg, key, "***")))
		}
		return nil
	})
	if err != nil {
		return err
	}
	if delivered {
		fmt.Fprintf(out, "Cursor key stored in the server's secrets file; %s no longer carries it.\n", envFile)
	} else {
		fmt.Fprintf(out, "No %s value in %s: set the Cursor key in Studio Settings, Models and keys, or fill the file and run this again.\n", cursor, envFile)
	}
	if BridgeBeside(bin, o.Getenv) == "" {
		fmt.Fprintln(out, "WARNING: cursor-sdk-bridge is not next to vibechat-server, so the Cursor agent stays off (Studio shows \"Cursor bridge missing\"). Install the vibechat-server package (it ships the bridge): sh install.sh --edition <file>.")
	} else {
		fmt.Fprintln(out, "cursor-sdk-bridge found next to vibechat-server.")
	}
	return nil
}
