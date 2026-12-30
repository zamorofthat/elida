//go:build darwin || linux

// Package mcpstdio verifies one local catalog over a private stdio connection.
// Its only tool operation is the fixed v1 catalog read.
package mcpstdio

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"elida/internal/mcpcatalog"
)

var errDiscovery = errors.New("MCP catalog discovery failed")

// Config is local to the trusted runner. Neither path comes from a job or tool.
type Config struct {
	Registration mcpcatalog.Registration
	Executable   string
	Resource     string
}

type Client struct {
	ctx     context.Context
	stop    context.CancelFunc
	done    chan struct{}
	binding mcpcatalog.Binding
	mu      sync.Mutex
	input   io.Writer
	active  *exchange
}

func (c *Client) Binding() mcpcatalog.Binding {
	if c.ctx.Err() != nil {
		return mcpcatalog.Binding{}
	}
	return c.binding
}

func (c *Client) Done() <-chan struct{} { return c.done }

func (c *Client) Close() {
	c.stop()
	<-c.done
}

// Open never retries or negotiates a different protocol. Cancellation of the
// caller's context also invalidates the process after discovery.
func Open(parent context.Context, cfg Config) (*Client, error) {
	if !cfg.Registration.Valid() || parent.Err() != nil {
		return nil, errDiscovery
	}
	ctx, stop := context.WithCancel(parent)
	timer := time.AfterFunc(5*time.Second, stop)
	c, err := start(ctx, stop, cfg)
	finishedInTime := timer.Stop()
	if err != nil {
		stop()
		return nil, errDiscovery
	}
	if !finishedInTime || ctx.Err() != nil {
		c.Close()
		return nil, errDiscovery
	}
	return c, nil
}

func start(ctx context.Context, stop context.CancelFunc, cfg Config) (*Client, error) {
	dir, err := os.MkdirTemp("", "elida-catalog-")
	if err != nil {
		return nil, errDiscovery
	}
	defer func() { _ = os.RemoveAll(dir) }()
	exe := filepath.Join(dir, "catalog-server")
	data := filepath.Join(dir, "catalog")
	if !snapshot(ctx, cfg.Executable, exe, cfg.Registration.BinarySHA256, true) ||
		!snapshot(ctx, cfg.Resource, data, cfg.Registration.ResourceSHA256, false) {
		return nil, errDiscovery
	}
	resource, err := os.OpenInRoot(dir, "catalog")
	if err != nil {
		return nil, errDiscovery
	}
	defer func() { _ = resource.Close() }()

	cmd := exec.CommandContext(ctx, exe) // #nosec G204 -- private copy verified against operator-pinned SHA-256
	cmd.Dir = "/"
	cmd.Env = []string{}
	cmd.ExtraFiles = []*os.File{resource}
	// Own the read end independently of Wait so process loss interrupts a read.
	output, writer, err := os.Pipe()
	if err != nil {
		return nil, errDiscovery
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		_ = output.Close()
		_ = writer.Close()
		return nil, errDiscovery
	}
	cmd.Stdout = writer
	err = cmd.Start()
	_ = writer.Close()
	if err != nil {
		_ = output.Close()
		_ = input.Close()
		return nil, errDiscovery
	}
	c := &Client{ctx: ctx, stop: stop, done: make(chan struct{}), binding: cfg.Registration.NewBinding()}
	go func() {
		_ = cmd.Wait()
		// Exit ends the generation immediately. A complete last reply may
		// still be buffered in the pipe. Let its owner drain it, bounded
		// even if a descendant retained a copy of the write descriptor.
		stop()
		c.mu.Lock()
		pending := c.active != nil
		c.mu.Unlock()
		if !pending || output.SetReadDeadline(time.Now().Add(resultBudget)) != nil {
			_ = output.Close()
		}
		close(c.done)
	}()
	reader := bufio.NewReaderSize(output, maxFrame+1)
	if discover(input, reader) != nil {
		_ = output.Close()
		c.Close()
		return nil, errDiscovery
	}
	c.input = input
	go func() {
		defer func() { _ = output.Close() }()
		c.watch(reader)
	}()
	return c, nil
}
