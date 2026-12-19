//go:build linux && !android

package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"ocijet/internal/atomicfile"
	"ocijet/internal/tarstream"
)

func findLoader(ctx context.Context, preferred string) (string, error) {
	names := []string{preferred}
	if preferred == "auto" {
		names = []string{"docker", "podman"}
	}
	for _, name := range names {
		bin, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if preferred != "auto" {
			return bin, nil
		}
		probe, stop := context.WithTimeout(ctx, 5*time.Second)
		err = exec.CommandContext(probe, bin, "info").Run()
		stop()
		if err == nil {
			return bin, nil
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return "", fmt.Errorf("no usable container runtime (%s), check docker info or podman info", preferred)
}

type contextWriter struct {
	ctx context.Context
	out io.Writer
}

func (w contextWriter) Write(b []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.out.Write(b)
}

func (s *session) export(images []tarstream.Image, loader string) error {
	write := func(out io.Writer) error {
		w := contextWriter{s.ctx, out}
		if s.format == "oci" {
			return tarstream.WriteOCIArchive(w, images)
		}
		return tarstream.WriteDockerTar(w, images)
	}
	if s.output != "" {
		return atomicfile.Write(s.output, write)
	}
	if loader == "" {
		return write(os.Stdout)
	}
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	load, stop := context.WithCancel(s.ctx)
	defer stop()
	cmd := exec.CommandContext(load, loader, "load")
	cmd.Stderr = os.Stderr
	if !s.quiet {
		cmd.Stdout = os.Stderr
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	writeErr := write(stdin)
	closeErr := stdin.Close()
	if writeErr != nil {
		stop()
	}
	err = cmd.Wait()
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	if writeErr != nil {
		return fmt.Errorf("stream to %s load: %w", loader, writeErr)
	}
	if err != nil {
		return fmt.Errorf("%s load: %w", loader, err)
	}
	return closeErr
}
