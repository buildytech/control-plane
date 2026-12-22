package cells

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type runningProc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (r *runningProc) alive() bool {
	select {
	case <-r.done:
		return false
	default:
		return true
	}
}

// Process runs each cell as a local factory-server process with its own data folder and loopback port. It is for one
// box and for tests: the cells share the machine's user, so the isolation between tenants is only the server's own
// (bubblewrap for agents and project tools). Production uses the incus driver.
type Process struct {
	Root   string // <data>/cells
	Server string // the factory-server binary
	Env    []string

	mu    sync.Mutex
	procs map[string]*runningProc
}

func (p *Process) Name() string { return "process" }

func (p *Process) dir(id string) string { return filepath.Join(p.Root, id) }

func (p *Process) env(id string, gwKey string) []string {
	d := p.dir(id)
	env := []string{
		"FACTORY_DATA_DIR=" + filepath.Join(d, "data"),
		"HOME=" + filepath.Join(d, "home"),
		"PATH=" + os.Getenv("PATH"),
		"LANG=C.UTF-8",
	}
	if gwKey != "" {
		env = append(env, "FACTORY_GW_KEY="+gwKey)
	}
	return append(env, p.Env...)
}

func (p *Process) Create(ctx context.Context, s Spec) (Info, error) {
	d := p.dir(s.ID)
	for _, sub := range []string{"data", "home"} {
		if err := os.MkdirAll(filepath.Join(d, sub), 0o700); err != nil {
			return Info{}, err
		}
	}
	dataDir := filepath.Join(d, "data")
	if err := os.WriteFile(filepath.Join(dataDir, "contour.json"), s.ContourJSON, 0o600); err != nil {
		return Info{}, err
	}
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, p.Server, "token", "new", "--data-dir", dataDir, "--label", "control-plane")
	cmd.Env = p.env(s.ID, "")
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return Info{}, fmt.Errorf("token new: %v: %s", err, strings.TrimSpace(errb.String()))
	}
	tok, err := ParseTokenOutput(out.String())
	if err != nil {
		return Info{}, err
	}
	api, err := FreePort()
	if err != nil {
		return Info{}, err
	}
	return Info{APIPort: api, DataDir: d, HostToken: tok}, nil
}

func (p *Process) Start(ctx context.Context, s Spec, in Info) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.procs == nil {
		p.procs = map[string]*runningProc{}
	}
	if pr, ok := p.procs[s.ID]; ok && pr.alive() {
		return nil
	}
	dataDir := filepath.Join(p.dir(s.ID), "data")
	if len(s.ContourJSON) > 0 {
		_ = os.WriteFile(filepath.Join(dataDir, "contour.json"), s.ContourJSON, 0o600)
	}
	p.killStale(s.ID)
	logf, err := os.OpenFile(filepath.Join(p.dir(s.ID), "server.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cmd := exec.Command(p.Server, "serve", "--listen", "127.0.0.1:"+strconv.Itoa(in.APIPort), "--data-dir", dataDir)
	cmd.Env = p.env(s.ID, s.GatewayKey)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		logf.Close()
		return err
	}
	pr := &runningProc{cmd: cmd, done: make(chan struct{})}
	p.procs[s.ID] = pr
	_ = os.WriteFile(p.pidFile(s.ID), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	go func() {
		_ = cmd.Wait()
		close(pr.done)
		logf.Close()
	}()
	return nil
}

func (p *Process) pidFile(id string) string { return filepath.Join(p.dir(id), "server.pid") }

// killStale stops a cell process left by an earlier control plane run (its pid file names a live factory-server).
func (p *Process) killStale(id string) {
	raw, err := os.ReadFile(p.pidFile(id))
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return
	}
	cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil || !bytes.Contains(cmdline, []byte(filepath.Base(p.Server))) || !bytes.Contains(cmdline, []byte("serve")) {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	for i := 0; i < 50; i++ {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func (p *Process) Stop(_ context.Context, id string) error {
	p.mu.Lock()
	pr, ok := p.procs[id]
	delete(p.procs, id)
	p.mu.Unlock()
	if !ok || pr.cmd.Process == nil {
		return nil
	}
	_ = syscall.Kill(-pr.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-pr.done:
	case <-time.After(8 * time.Second):
		_ = syscall.Kill(-pr.cmd.Process.Pid, syscall.SIGKILL)
		<-pr.done
	}
	return nil
}

func (p *Process) Running(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	pr, ok := p.procs[id]
	return ok && pr.alive()
}

func (p *Process) Delete(ctx context.Context, id string) error {
	_ = p.Stop(ctx, id)
	return os.RemoveAll(p.dir(id))
}

// StopAll stops every cell (shutdown).
func (p *Process) StopAll() {
	p.mu.Lock()
	ids := make([]string, 0, len(p.procs))
	for id := range p.procs {
		ids = append(ids, id)
	}
	p.mu.Unlock()
	for _, id := range ids {
		_ = p.Stop(context.Background(), id)
	}
}
