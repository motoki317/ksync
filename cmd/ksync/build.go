package main

import (
	"context"
	"fmt"
	"sync"

	"github.com/motoki317/ksync/internal/build"
	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/loop"
)

// Builds use the app context. A shared import must survive cancellation of any one app.
func makeBuildFunc(runCtx context.Context, cfg *config.Config, prog *progress, kubeContext string) loop.BuildFunc {
	groupCmd := make(map[string]string, len(cfg.BuildGroups))
	groupParallel := make(map[string]bool, len(cfg.BuildGroups))
	for _, g := range cfg.BuildGroups {
		groupCmd[g.Name] = g.Command
		groupParallel[g.Name] = g.Parallel
	}
	// Group commands need not support concurrent runs. Share one gate across apps
	// so runs of the same group overlap only when it opts in.
	groupGate := &build.GroupGate{}
	// A content-addressed ref names one image, so one import per session is enough.
	var mu sync.Mutex
	imported := map[string]bool{}
	// Image imports cannot run concurrently. One loader batches and serializes them across apps.
	loader := &build.Loader{Command: cfg.ImageLoad.Command, KubeContext: kubeContext}
	return func(ctx context.Context, app string, builds []config.Build) ([]string, error) {
		if len(builds) == 0 {
			return nil, nil
		}
		pipe := prog.pipeline(app)
		// The caller supplies one ungrouped build or members of the same group.
		label := builds[0].Name
		if group := builds[0].Group; group != "" {
			label = fmt.Sprintf("%s (%d)", group, len(builds))
		}
		stage := pipe.Build(label)
		var refs []string
		var err error
		if group := builds[0].Group; group != "" {
			err = groupGate.Run(group, groupParallel[group], func() error {
				var e error
				refs, e = (&build.Builder{Output: stage, KubeContext: kubeContext}).BuildGroup(ctx, groupCmd[group], builds)
				return e
			})
		} else {
			var ref string
			ref, err = (&build.Builder{Output: stage, KubeContext: kubeContext}).Build(ctx, builds[0])
			refs = []string{ref}
		}
		stage.Done(err)
		if err != nil {
			return nil, err
		}
		if cfg.ImageLoad.Command != "" {
			mu.Lock()
			fresh := make([]string, 0, len(refs))
			for _, ref := range refs {
				if !imported[ref] {
					fresh = append(fresh, ref)
				}
			}
			mu.Unlock()
			if len(fresh) > 0 {
				stage := pipe.Import(label)
				err := loader.Load(runCtx, stage, fresh)
				stage.Done(err)
				if err != nil {
					return nil, err
				}
				mu.Lock()
				for _, ref := range fresh {
					imported[ref] = true
				}
				mu.Unlock()
			}
		}
		return refs, nil
	}
}
