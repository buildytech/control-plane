package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"sync"
	"time"


	"github.com/buildytech/control-plane/internal/cells"
	"github.com/buildytech/control-plane/internal/store"
)

func (s *Server) lockFor(ws string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.wakeMu[ws]
	if !ok {
		m = &sync.Mutex{}
		s.wakeMu[ws] = m
	}
	return m
}

func (s *Server) spec(wsID string) (cells.Spec, error) {
	contour, err := cells.Contour(s.ed, "http://"+s.cfg.Listen+"/gw", s.cfg.PiNode, s.cfg.PiDir)
	if err != nil {
		return cells.Spec{}, err
	}
	return cells.Spec{ID: wsID, ContourJSON: contour, GatewayKey: cells.GatewayKey(s.cfg.Secret, wsID)}, nil
}

func (s *Server) info(c *store.Record) cells.Info {
	return cells.Info{APIPort: c.GetInt("api_port"), PreviewPort: c.GetInt("preview_port"), DataDir: c.GetString("data_dir"), HostToken: c.GetString("host_token")}
}

func (s *Server) client(c *store.Record) cells.Client {
	return cells.Client{Port: c.GetInt("api_port"), Token: c.GetString("host_token")}
}

// ensureCell creates the workspace's cell (stopped) if it has none.
func (s *Server) ensureCell(ctx context.Context, ws *store.Record) (*store.Record, error) {
	l := s.lockFor(ws.ID)
	l.Lock()
	defer l.Unlock()
	if c, err := s.cellOf(ws.ID); err == nil {
		return c, nil
	}
	sp, err := s.spec(ws.ID)
	if err != nil {
		return nil, err
	}
	in, err := s.cfg.Driver.Create(ctx, sp)
	if err != nil {
		return nil, fmt.Errorf("create cell: %w", err)
	}
	c := s.store.NewRecord(store.Cells)
	c.Set("workspace", ws.ID)
	c.Set("driver", s.cfg.Driver.Name())
	c.Set("status", "sleeping")
	c.Set("api_port", in.APIPort)
	c.Set("preview_port", in.PreviewPort)
	c.Set("data_dir", in.DataDir)
	c.Set("host_token", in.HostToken)
	sum := sha256.Sum256([]byte(sp.GatewayKey))
	c.Set("gw_token_hash", hex.EncodeToString(sum[:]))
	c.Set("last_active", store.Now())
	if err := s.store.Save(c); err != nil {
		return nil, err
	}
	store.AuditLog(s.store, ws.ID, "system", "cell.create", s.cfg.Driver.Name())
	return c, nil
}

// wake starts the cell if it is not answering and waits until it does (the SLO's cell wake time is recorded).
func (s *Server) wake(ctx context.Context, ws *store.Record) (*store.Record, error) {
	c, err := s.ensureCell(ctx, ws)
	if err != nil {
		return nil, err
	}
	l := s.lockFor(ws.ID)
	l.Lock()
	defer l.Unlock()
	if c, err = s.store.FindByID(store.Cells, c.ID); err != nil {
		return nil, err
	}
	cl := s.client(c)
	if c.GetString("status") == "running" && s.cfg.Driver.Running(ws.ID) && cl.Hello(ctx) == nil {
		return c, nil
	}
	if c.GetString("status") == "running" && s.cfg.Driver.Name() != "process" && cl.Hello(ctx) == nil {
		return c, nil
	}
	start := time.Now()
	sp, err := s.spec(ws.ID)
	if err != nil {
		return nil, err
	}
	if err := s.cfg.Driver.Start(ctx, sp, s.info(c)); err != nil {
		return nil, fmt.Errorf("start cell: %w", err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if cl.Hello(ctx) == nil {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("cell did not answer within 60s")
		}
		time.Sleep(150 * time.Millisecond)
	}
	ms := time.Since(start).Milliseconds()
	c.Set("status", "running")
	c.Set("last_wake_ms", ms)
	c.Set("last_active", store.Now())
	if err := s.store.Save(c); err != nil {
		return nil, err
	}
	store.AuditLog(s.store, ws.ID, "system", "cell.wake", strconv.FormatInt(ms, 10)+"ms")
	return c, nil
}

func (s *Server) sleepCell(ctx context.Context, c *store.Record) error {
	l := s.lockFor(c.GetString("workspace"))
	l.Lock()
	defer l.Unlock()
	if err := s.cfg.Driver.Stop(ctx, c.GetString("workspace")); err != nil {
		return err
	}
	c.Set("status", "sleeping")
	return s.store.Save(c)
}

// MarkAllSleeping is called at boot with the process driver: no cell process survives a restart of the control plane.
func (s *Server) MarkAllSleeping() {
	cs, err := s.store.FindMany(store.Cells, "status = ?", "", 1000, 0, "running")
	if err != nil {
		return
	}
	for _, c := range cs {
		c.Set("status", "sleeping")
		_ = s.store.Save(c)
	}
}
