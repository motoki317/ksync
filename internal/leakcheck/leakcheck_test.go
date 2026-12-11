package leakcheck

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
)

// allowlist holds generic, non-identifying names that legitimately appear in tracked docs and
// fixtures (the documented dev context, well-known namespaces, the AWS profile placeholder).
// Compared lowercased. Everything else derived from the local kubeconfig is treated as private.
var allowlist = map[string]bool{
	"docker-desktop":   true,
	"minikube":         true,
	"kind":             true,
	"k3s":              true,
	"k3d":              true,
	"default":          true,
	"kube-system":      true,
	"kube-public":      true,
	"kube-node-lease":  true,
	"kubernetes":       true,
	"kubernetes-admin": true,
	"aws_profile":      true,
	"local":            true,
	"in-cluster":       true,
}

// minKubeconfigTokenLen drops kubeconfig-derived names too short to scan for without false
// positives ("prod", "dev"). Explicit `.leakcheck`/env tokens bypass this — the operator chose
// them deliberately.
const minKubeconfigTokenLen = 5

var (
	accountID = regexp.MustCompile(`\b\d{12}\b`)    // an AWS account number
	arnTail   = regexp.MustCompile(`/([^/:\s]+)\z`) // the resource name after the last '/' of an ARN
)

// TestRepoFilesDoNotLeakLocalNames fails if any real local identifier reaches a committable
// file (tracked or untracked-but-not-ignored). The forbidden set comes from the live
// environment, never from hardcoded names — so this test stays cluster-agnostic while still
// catching a name that only the author's machine knows.
func TestRepoFilesDoNotLeakLocalNames(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Skipf("repo root not found: %v", err)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}

	forbidden, err := collectForbidden(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(forbidden) == 0 {
		t.Skip("no local identifiers present (no kubeconfig names, no .leakcheck) — nothing to guard")
	}

	var violations []string
	for _, tok := range forbidden {
		files, err := gitGrep(root, tok)
		if err != nil {
			t.Fatalf("git grep %q: %v", tok, err)
		}
		if len(files) > 0 {
			violations = append(violations, fmt.Sprintf("%q → %s", tok, strings.Join(files, ", ")))
		}
	}
	if len(violations) > 0 {
		sort.Strings(violations)
		t.Fatalf("repo files leak local/environment identifiers — scrub them and keep real names out of the repo "+
			"(see AGENTS.md):\n  %s", strings.Join(violations, "\n  "))
	}
}

// collectForbidden builds the denylist from the local kubeconfig (context/cluster/auth names,
// each context's namespace, ARN account IDs + resource names) plus the optional gitignored
// `.leakcheck` file and KSYNC_LEAKCHECK_EXTRA env var.
func collectForbidden(root string) ([]string, error) {
	set := map[string]bool{}

	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		// An ARN context/cluster name (arn:aws:eks:…:<account>:cluster/<name>) is itself never in
		// the repo, but its account ID and cluster name must not be — forbid those parts, not the ARN.
		if strings.Contains(name, "arn:") {
			for _, id := range accountID.FindAllString(name, -1) {
				addToken(set, id, true)
			}
			if m := arnTail.FindStringSubmatch(name); m != nil {
				addToken(set, m[1], false)
			}
			return
		}
		addToken(set, name, false)
	}

	if cfg, err := clientcmd.NewDefaultClientConfigLoadingRules().Load(); err == nil {
		for n, c := range cfg.Contexts {
			add(n)
			add(c.Namespace)
		}
		for n := range cfg.Clusters {
			add(n)
		}
		for n := range cfg.AuthInfos {
			add(n)
		}
	}

	tokens, err := readDenylist(root)
	if err != nil {
		return nil, err
	}
	for _, tok := range tokens {
		if !allowlist[strings.ToLower(tok)] {
			set[tok] = true // explicit: used verbatim, no length filter
		}
	}

	out := make([]string, 0, len(set))
	for tok := range set {
		out = append(out, tok)
	}
	sort.Strings(out)
	return out, nil
}

func addToken(set map[string]bool, tok string, isAccountID bool) {
	tok = strings.TrimSpace(tok)
	if tok == "" || allowlist[strings.ToLower(tok)] {
		return
	}
	if !isAccountID && len([]rune(tok)) < minKubeconfigTokenLen {
		return
	}
	set[tok] = true
}

// readDenylist reads extra forbidden tokens an operator lists for product/service names that a
// kubeconfig can't surface. The file is gitignored; one token per line, '#' comments allowed.
func readDenylist(root string) ([]string, error) {
	var toks []string
	if env := os.Getenv("KSYNC_LEAKCHECK_EXTRA"); env != "" {
		toks = append(toks, strings.FieldsFunc(env, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n'
		})...)
	}
	path := filepath.Join(root, ".leakcheck")
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			// A dangling symlink is a configured denylist, not an absent one.
			if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
				return toks, nil
			}
		}
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		toks = append(toks, line)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return toks, nil
}

// gitGrep returns the repo files containing token (case-insensitive, literal). `--untracked`
// extends the scan to files not yet staged — a leak is caught before it can be committed —
// while still honoring .gitignore (HANDOFF.md and .leakcheck stay exempt). Lock/sum files are
// excluded — a 12-digit dependency hash is not an account-ID leak.
func gitGrep(root, token string) ([]string, error) {
	cmd := exec.Command("git", "grep", "-I", "-F", "-i", "-l", "--untracked", "-e", token,
		"--", ".", ":!go.sum", ":!flake.lock", ":!.leakcheck")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return nil, nil // git grep exits 1 on no match
		}
		return nil, err
	}
	var files []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l != "" {
			files = append(files, l)
		}
	}
	return files, nil
}

func repoRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", fmt.Errorf("runtime.Caller failed")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found above %s", filepath.Dir(file))
		}
		dir = parent
	}
}

func TestCollectForbidden(t *testing.T) {
	t.Setenv("KUBECONFIG", os.DevNull)
	t.Setenv("KSYNC_LEAKCHECK_EXTRA", "env-token")
	for _, tc := range []struct {
		name  string
		setup func(string) error
		want  []string
	}{
		{"missing", nil, []string{"env-token"}},
		{"valid", func(p string) error { return os.WriteFile(p, []byte("# ignored\n\n file-token \n"), 0600) }, []string{"env-token", "file-token"}},
		{"directory", func(p string) error { return os.Mkdir(p, 0700) }, nil},
		{"partial", func(p string) error {
			return os.WriteFile(p, []byte("first-token\n#"+strings.Repeat("x", bufio.MaxScanTokenSize)+"\nlast-token"), 0600)
		}, nil},
		{"symlink loop", func(p string) error { return os.Symlink(p, p) }, nil},
		{"dangling symlink", func(p string) error { return os.Symlink("missing-target", p) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.setup != nil {
				if err := tc.setup(filepath.Join(root, ".leakcheck")); err != nil {
					t.Fatal(err)
				}
			}
			got, err := collectForbidden(root)
			if (err != nil) != (tc.want == nil) || !slices.Equal(got, tc.want) {
				t.Fatalf("collectForbidden() = %v, %v; want %v, error=%t", got, err, tc.want, tc.want == nil)
			}
		})
	}
}
