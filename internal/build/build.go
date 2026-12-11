package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/motoki317/ksync/internal/config"
)

// ExecFunc runs argv in dir with env appended to the inherited environment
// and writes stdout and stderr to their respective writers.
type ExecFunc func(ctx context.Context, dir string, env []string, argv []string, stdout, stderr io.Writer) error

// Builder produces images in the local docker daemon.
type Builder struct {
	// Exec defaults to running real processes.
	Exec ExecFunc
	// Output defaults to stderr, where Docker reports build progress.
	Output io.Writer
	// KubeContext sets $KSYNC_CONTEXT for command builds. If empty, no entry is added.
	KubeContext string
}

func (bd *Builder) commandIO() (ExecFunc, io.Writer) {
	execFn := bd.Exec
	if execFn == nil {
		execFn = runProcess
	}
	out := bd.Output
	if out == nil {
		out = os.Stderr
	}
	return execFn, out
}

// tempTag is where command builds must leave their result ($KSYNC_IMAGE); the
// content-addressed tag replaces it immediately after, so the temp tag always
// points at the latest command-build output.
const tempTag = "ksync-build"

// Build returns <image>:ksync-<12 hex digits>. Identical fingerprints keep the same
// ref so an unchanged rebuild does not trigger a rollout.
func (bd *Builder) Build(ctx context.Context, b config.Build) (string, error) {
	execFn, out := bd.commandIO()

	tmpRef := b.Image + ":" + tempTag
	if b.Command == "" {
		argv := []string{"docker", "build", "--provenance=false", "-t", tmpRef, "-f", b.Dockerfile, b.Context}
		if err := execFn(ctx, b.Context, nil, argv, out, out); err != nil {
			return "", fmt.Errorf("building %s: %w", b.Image, err)
		}
	} else {
		env := withContext(bd.KubeContext, "KSYNC_IMAGE="+tmpRef)
		if err := execFn(ctx, b.Context, env, []string{"sh", "-c", b.Command}, out, out); err != nil {
			return "", fmt.Errorf("build command for %s: %w", b.Image, err)
		}
	}
	ref, err := contentTag(ctx, execFn, b.Context, b.Image, tmpRef, out)
	if err != nil {
		return "", fmt.Errorf("building %s: %w", b.Image, err)
	}
	return ref, nil
}

// BuildGroup runs command once in the shared context. It must produce the temporary refs
// in newline-separated $KSYNC_IMAGES. Returned content tags follow builds order.
func (bd *Builder) BuildGroup(ctx context.Context, command string, builds []config.Build) ([]string, error) {
	if len(builds) == 0 {
		return nil, nil
	}
	execFn, out := bd.commandIO()

	dir := builds[0].Context
	tmpRefs := make([]string, len(builds))
	for i, b := range builds {
		tmpRefs[i] = b.Image + ":" + tempTag
	}
	env := withContext(bd.KubeContext, "KSYNC_IMAGES="+strings.Join(tmpRefs, "\n"))
	if err := execFn(ctx, dir, env, []string{"sh", "-c", command}, out, out); err != nil {
		return nil, fmt.Errorf("build group command: %w", err)
	}

	refs := make([]string, len(builds))
	for i, b := range builds {
		ref, err := contentTag(ctx, execFn, dir, b.Image, tmpRefs[i], out)
		if err != nil {
			return nil, fmt.Errorf("build group result %s: %w", tmpRefs[i], err)
		}
		refs[i] = ref
	}
	return refs, nil
}

// Fingerprint the runtime config and layer diffIDs. Build timestamps can change the
// config ID without changing either, triggering needless rollouts.
const fingerprintFormat = "{{json .Config}}{{json .RootFS.Layers}}"

// Retag from the temporary name: Docker’s containerd store cannot resolve the
// build-reported config digest as the source of docker tag.
func contentTag(ctx context.Context, execFn ExecFunc, dir, image, tmpRef string, out io.Writer) (string, error) {
	var buf strings.Builder
	argv := []string{"docker", "image", "inspect", "--format", fingerprintFormat, tmpRef}
	if err := execFn(ctx, dir, nil, argv, &buf, out); err != nil {
		return "", fmt.Errorf("inspecting %s: %w", tmpRef, err)
	}
	tag, err := devTag(buf.String())
	if err != nil {
		return "", err
	}
	ref := image + ":" + tag
	if err := execFn(ctx, dir, nil, []string{"docker", "tag", tmpRef, ref}, out, out); err != nil {
		return "", fmt.Errorf("tagging %s: %w", ref, err)
	}
	return ref, nil
}

func withContext(kubeContext string, base ...string) []string {
	if kubeContext == "" {
		return base
	}
	return append(base, "KSYNC_CONTEXT="+kubeContext)
}

// Tag returns the part of a Build ref used for a render-time image override.
func Tag(ref string) string {
	return ref[strings.LastIndex(ref, ":")+1:]
}

// Twelve hex digits match Docker’s short IDs and suffice for a local image store.
func devTag(fingerprint string) (string, error) {
	fingerprint = strings.TrimSpace(fingerprint)
	if fingerprint == "" {
		return "", fmt.Errorf("empty image fingerprint")
	}
	sum := sha256.Sum256([]byte(fingerprint))
	return "ksync-" + hex.EncodeToString(sum[:])[:12], nil
}

func runProcess(ctx context.Context, dir string, env []string, argv []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}
