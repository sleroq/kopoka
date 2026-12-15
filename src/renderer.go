package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

const rendererServerMagic = "KPR1"

type rendererKey struct {
	path    string
	modUnix int64
}

type rendererWorker struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr bytes.Buffer
}

func startRendererWorker(bin string) (*rendererWorker, error) {
	cmd := exec.Command(bin, "--server")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	w := &rendererWorker{cmd: cmd, stdin: stdin, stdout: bufio.NewReaderSize(stdout, 64*1024)}
	cmd.Stderr = &w.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var magic [4]byte
	if _, err := io.ReadFull(w.stdout, magic[:]); err != nil {
		w.close()
		return nil, fmt.Errorf("starting renderer worker: %w: %s", err, w.stderr.String())
	}
	if string(magic[:]) != rendererServerMagic {
		w.close()
		return nil, fmt.Errorf("unexpected renderer worker handshake")
	}
	return w, nil
}

func (w *rendererWorker) close() {
	_ = w.stdin.Close()
	if w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
	_ = w.cmd.Wait()
}

func (w *rendererWorker) call(ctx context.Context, input []byte) ([]byte, bool, error) {
	stop := context.AfterFunc(ctx, func() {
		if w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
	})
	defer stop()

	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(input)))
	if _, err := w.stdin.Write(header[:]); err != nil {
		return nil, true, err
	}
	if _, err := w.stdin.Write(input); err != nil {
		return nil, true, err
	}

	var respHeader [5]byte
	if _, err := io.ReadFull(w.stdout, respHeader[:]); err != nil {
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		return nil, true, fmt.Errorf("reading renderer output: %w: %s", err, w.stderr.String())
	}
	status := respHeader[0]
	size := binary.BigEndian.Uint32(respHeader[1:5])
	payload := make([]byte, size)
	if _, err := io.ReadFull(w.stdout, payload); err != nil {
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		return nil, true, fmt.Errorf("reading renderer payload: %w: %s", err, w.stderr.String())
	}
	if status != 0 {
		return nil, false, fmt.Errorf("rendering image: %s", string(payload))
	}
	return payload, false, nil
}

type rendererPool struct {
	mu      sync.Mutex
	key     rendererKey
	idle    []*rendererWorker
	support map[rendererKey]bool
	slots   chan struct{}
}

var defaultRenderers = &rendererPool{
	support: make(map[rendererKey]bool),
	slots:   make(chan struct{}, min(max(runtime.GOMAXPROCS(0), 2), 6)),
}

func resolveRenderer() (string, rendererKey, error) {
	name := os.Getenv("KOPOKA_RENDERER")
	if name == "" {
		name = "kopoka-render"
	}
	resolved, err := exec.LookPath(name)
	if err != nil {
		return name, rendererKey{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return resolved, rendererKey{}, err
	}
	return resolved, rendererKey{path: resolved, modUnix: info.ModTime().UnixNano()}, nil
}

func (p *rendererPool) supportsServer(bin string, key rendererKey) bool {
	p.mu.Lock()
	supported, ok := p.support[key]
	p.mu.Unlock()
	if ok {
		return supported
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--server-check")
	cmd.Stdin = bytes.NewReader(nil)
	out, err := cmd.Output()
	supported = err == nil && string(out) == rendererServerMagic
	p.mu.Lock()
	p.support[key] = supported
	p.mu.Unlock()
	return supported
}

func (p *rendererPool) acquire(bin string, key rendererKey) (*rendererWorker, error) {
	p.mu.Lock()
	if p.key != key {
		old := p.idle
		p.idle = nil
		p.key = key
		p.mu.Unlock()
		for _, w := range old {
			w.close()
		}
		return startRendererWorker(bin)
	}
	if n := len(p.idle); n > 0 {
		w := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()
		return w, nil
	}
	p.mu.Unlock()
	return startRendererWorker(bin)
}

func (p *rendererPool) release(key rendererKey, w *rendererWorker) {
	p.mu.Lock()
	if p.key == key && len(p.idle) < cap(p.slots) {
		p.idle = append(p.idle, w)
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	w.close()
}

func (p *rendererPool) call(bin string, key rendererKey, input []byte) ([]byte, error) {
	p.slots <- struct{}{}
	defer func() { <-p.slots }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for attempt := range 2 {
		w, err := p.acquire(bin, key)
		if err != nil {
			return nil, fmt.Errorf("rendering image: %w", err)
		}
		out, broken, err := w.call(ctx, input)
		if !broken {
			p.release(key, w)
			return out, err
		}
		w.close()
		if attempt == 1 || ctx.Err() != nil {
			return nil, fmt.Errorf("rendering image: %w", err)
		}
	}
	return nil, errors.New("rendering image: worker retry exhausted")
}

func rendererUsesServer() bool {
	bin, key, err := resolveRenderer()
	if err != nil {
		return false
	}
	return defaultRenderers.supportsServer(bin, key)
}

func runRenderer(request any) ([]byte, error) {
	input, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	bin, key, err := resolveRenderer()
	if err != nil {
		return nil, fmt.Errorf("rendering image: %w", err)
	}
	if defaultRenderers.supportsServer(bin, key) {
		return defaultRenderers.call(bin, key, input)
	}
	return runRendererOnce(bin, input)
}

func runRendererOnce(bin string, input []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Stdin = bytes.NewReader(input)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("rendering image: %w: %s", err, stderr.String())
	}
	return out.Bytes(), nil
}
