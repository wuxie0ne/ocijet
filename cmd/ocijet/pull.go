//go:build linux && !android

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"ocijet/internal/downloader"
	"ocijet/internal/imageref"
	"ocijet/internal/localstore"
	"ocijet/internal/registry"
	"ocijet/internal/tarstream"
)

type preparedLayer struct {
	file tarstream.LayerFile
	size int64
}

type puller struct {
	*session
	cache              *downloader.BlobCache
	localBin, reuseDir string
	index              map[string]localstore.ImageRef
	indexed            bool
	prepared           map[string]preparedLayer
}

func runPull(ctx context.Context, args []string) error {
	opts, refs, err := imageOptions("pull", args)
	if err != nil {
		return err
	}
	s, err := newSession(ctx, opts)
	if err != nil {
		return err
	}
	defer s.close()
	started := time.Now()
	var loader string
	if s.load {
		loader, err = findLoader(s.ctx, s.runtime)
		if err != nil {
			return err
		}
	}
	cache, err := downloader.NewBlobCache(s.cfg.CacheDir, s.cfg.CacheMaxGB)
	if err != nil {
		return err
	}
	lock, err := cache.Lock(false)
	if err != nil {
		return err
	}
	defer func() {
		_ = lock.Close()
		if !s.noCache {
			cache.Prune()
		}
	}()
	p := &puller{session: s, cache: cache, prepared: make(map[string]preparedLayer)}
	if s.format == "docker" && s.reuse != "off" {
		if s.reuse == "auto" && loader != "" {
			p.localBin = loader
		} else {
			p.localBin = localstore.DetectRuntime(s.reuse)
		}
	}
	defer func() {
		if p.reuseDir != "" {
			_ = os.RemoveAll(p.reuseDir)
		}
	}()
	images := make([]tarstream.Image, 0, len(refs))
	for _, ref := range refs {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if !s.quiet {
			fmt.Fprintf(os.Stderr, "Pulling %s  %s\n", ref.String(), s.target)
		}
		image, err := p.pullImage(ref)
		if err != nil {
			return err
		}
		images = append(images, image)
	}
	if err := s.export(images, loader); err != nil {
		return err
	}
	if !s.quiet {
		destination := "stdout"
		if loader != "" {
			destination = filepath.Base(loader)
		} else if s.output != "" {
			destination = s.output
		}
		fmt.Fprintf(os.Stderr, "Done · %s → %s · %s\n", countLabel(len(images), "image"), destination, time.Since(started).Round(time.Millisecond))
	}
	return nil
}

func (p *puller) pullImage(ref imageref.Ref) (tarstream.Image, error) {
	img, clients, err := p.resolve(ref)
	if err != nil {
		return tarstream.Image{}, err
	}
	layers := img.Manifest.Layers
	result := tarstream.Image{RepoTag: ref.RepoTag(), Manifest: img.Manifest, Platform: img.Platform, Config: img.Config, Layers: make([]tarstream.LayerFile, len(layers))}
	if p.format == "oci" && ref.Tag != "" {
		result.RepoTag = ref.Registry + "/" + ref.Repository + ":" + ref.Tag
	}
	progress := newProgress(p.session, layers)
	progress.log("  %s · %s · manifest via %s", countLabel(len(layers), "layer"), countLabel(len(clients), "mirror"), img.Source.Mirror.Name)
	reused := p.localLayers(img)
	opts := downloader.Options{
		ChunkSize: p.cfg.ChunkSizeBytes(), MaxBulkChunks: p.cfg.MaxBulkChunks, WorkersPerMir: p.cfg.WorkersPerMirror,
		MaxConnections: p.cfg.MaxConnections, LimitRate: p.rate, OnResume: progress.resume,
	}
	if p.verbose {
		opts.Logf = progress.log
	}
	dl := downloader.NewMultiDownloader(clients, p.cache, opts)
	// Resolve duplicates before launching workers. Only the first index of
	// each blob gets a job, and each worker owns a distinct result slot.
	seen := make(map[string]int)
	jobs := make(chan int, len(layers))
	for i, l := range layers {
		if _, ok := seen[l.Digest]; ok {
			continue
		}
		seen[l.Digest] = i
		if prev, ok := p.prepared[l.Digest]; ok {
			if prev.size != l.Size {
				return tarstream.Image{}, fmt.Errorf("conflicting layer sizes for %s", l.Digest)
			}
			result.Layers[i] = prev.file
			progress.finish(i, "shared")
		} else if path, ok := reused[l.Digest]; ok {
			result.Layers[i] = tarstream.LayerFile{Digest: l.Digest, Path: path}
			progress.finish(i, "local")
		} else {
			jobs <- i
		}
	}
	close(jobs)
	ctx, cancel := context.WithCancelCause(p.ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	workers := min(p.cfg.Jobs, len(jobs))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				l := layers[i]
				progress.update(i, 0, 0)
				path, hit, err := dl.DownloadBlob(ctx, ref.Repository, l.Digest, l.Size, func(n, _, bps int64) { progress.update(i, n, bps) })
				if err != nil {
					cancel(fmt.Errorf("layer %.19s: %w", l.Digest, err))
					return
				}
				result.Layers[i] = tarstream.LayerFile{Digest: l.Digest, Path: path}
				if hit {
					progress.finish(i, "cached")
				} else {
					progress.finish(i, "downloaded")
				}
			}
		}()
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		progress.clear()
		return tarstream.Image{}, err
	}
	for i, l := range layers {
		if first := seen[l.Digest]; first != i {
			result.Layers[i] = result.Layers[first]
			progress.finish(i, "shared")
		}
		p.prepared[l.Digest] = preparedLayer{result.Layers[i], l.Size}
	}
	progress.summary()
	return result, nil
}

func (p *puller) localLayers(img *registry.Image) map[string]string {
	if p.localBin == "" {
		return nil
	}
	layers := img.Manifest.Layers
	ids, err := localstore.ParseConfigDiffIDs(img.Config)
	if err != nil || len(ids) != len(layers) {
		return nil
	}
	byImage := make(map[string][]localstore.WantedLayer)
	for i, l := range layers {
		if _, shared := p.prepared[l.Digest]; shared || p.cache.HasSize(l.Digest, l.Size) {
			continue
		}
		if !p.indexed {
			p.indexed = true
			p.index, err = localstore.IndexLocalLayers(p.ctx, p.localBin)
			if err != nil && p.reuse == "auto" && filepath.Base(p.localBin) == "docker" && p.ctx.Err() == nil {
				if podman := localstore.DetectRuntime("podman"); podman != "" {
					p.localBin = podman
					p.index, err = localstore.IndexLocalLayers(p.ctx, podman)
				}
			}
			if err != nil {
				p.debug("[local] inspect failed: %v", err)
			}
		}
		if match, ok := p.index[ids[i]]; ok {
			byImage[match.ImageID] = append(byImage[match.ImageID], localstore.WantedLayer{Digest: l.Digest, DiffID: ids[i]})
		}
	}
	if len(byImage) == 0 {
		return nil
	}
	if p.reuseDir == "" {
		p.reuseDir, err = os.MkdirTemp(filepath.Join(p.cfg.CacheDir, "tmp"), "reuse-*")
		if err != nil {
			p.debug("[local] %v", err)
			return nil
		}
	}
	reused := make(map[string]string)
	for id, wanted := range byImage {
		got, err := localstore.ExtractFromImage(p.ctx, p.localBin, id, wanted, p.reuseDir)
		if err != nil {
			p.debug("[local] extract: %v", err)
		}
		for dg, path := range got {
			reused[dg] = path
		}
	}
	return reused
}

func countLabel(n int, name string) string {
	if n != 1 {
		name += "s"
	}
	return fmt.Sprintf("%d %s", n, name)
}
