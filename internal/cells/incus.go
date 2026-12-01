package cells

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Runner runs a command (exec.Command by default; replaced in tests).
type Runner func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)

func execRunner(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// Incus runs each cell as an unprivileged Incus container from a prepared image (vibechat-server installed, the
// same profile as the setup wizard: limits, the btrfs root quota, the egress ACL), with proxy devices that put the
// cell's API and preview gateway on host loopback ports. Sleep = incus stop, wake = incus start.
// NOT verified on the box of the first delivery (no Incus there); it follows the wizard's provision steps.
type Incus struct {
	Image   string // e.g. "vibechat-cell"
	Profile string // e.g. "vibechat"
	Run     Runner
}

func (i *Incus) Name() string { return "incus" }

func (i *Incus) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	r := i.Run
	if r == nil {
		r = execRunner
	}
	return r(ctx, stdin, "incus", args...)
}

func container(id string) string { return "cell-" + id }

func (i *Incus) Create(ctx context.Context, s Spec) (Info, error) {
	name := container(s.ID)
	if _, err := i.run(ctx, nil, "launch", i.Image, name, "--profile", i.Profile); err != nil {
		return Info{}, err
	}
	if _, err := i.run(ctx, s.ContourJSON, "file", "push", "-", name+"/var/lib/vibechat/contour.json", "--mode", "0600", "--uid", "0", "--gid", "0"); err != nil {
		return Info{}, err
	}
	out, err := i.run(ctx, nil, "exec", name, "--", "sudo", "-u", "vibechat", "vibechat-server", "token", "new")
	if err != nil {
		return Info{}, err
	}
	api, err := FreePort()
	if err != nil {
		return Info{}, err
	}
	pv, err := FreePort()
	if err != nil {
		return Info{}, err
	}
	for dev, ports := range map[string][2]int{"api": {api, 18120}, "preview": {pv, 18121}} {
		if _, err := i.run(ctx, nil, "config", "device", "add", name, dev, "proxy",
			"listen=tcp:127.0.0.1:"+strconv.Itoa(ports[0]), "connect=tcp:127.0.0.1:"+strconv.Itoa(ports[1])); err != nil {
			return Info{}, err
		}
	}
	tok := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	return Info{APIPort: api, PreviewPort: pv, DataDir: name, HostToken: tok}, nil
}

func (i *Incus) Start(ctx context.Context, s Spec, _ Info) error {
	name := container(s.ID)
	if s.GatewayKey != "" {
		if _, err := i.run(ctx, []byte("VIBECHAT_GW_KEY="+s.GatewayKey+"\n"), "file", "push", "-", name+"/etc/vibechat/gateway.env", "--mode", "0600"); err != nil {
			return err
		}
	}
	_, err := i.run(ctx, nil, "start", name)
	if err != nil && strings.Contains(err.Error(), "already running") {
		return nil
	}
	return err
}

func (i *Incus) Stop(ctx context.Context, id string) error {
	_, err := i.run(ctx, nil, "stop", container(id))
	return err
}

func (i *Incus) Running(string) bool { return false }

func (i *Incus) Delete(ctx context.Context, id string) error {
	_, err := i.run(ctx, nil, "delete", "--force", container(id))
	return err
}
