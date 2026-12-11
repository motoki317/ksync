package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestQuickstartRendersOffline(t *testing.T) {
	t.Setenv("KUBECONFIG", "/dev/null")
	t.Chdir("../../docs/example")
	guide, err := os.ReadFile("../quickstart.md")
	if err != nil {
		t.Fatal(err)
	}
	_, block, ok := strings.Cut(string(guide), "```bash\n")
	line, _, closed := strings.Cut(block, "\n```")
	if !ok || !closed || !strings.HasPrefix(line, "ksync render --offline-render ") {
		t.Fatal("the first quickstart command must render offline")
	}
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "`docs/example/`") || !strings.Contains(string(readme), "`"+line+"`") {
		t.Fatal("README must name the example directory and its offline command")
	}
	out, err := os.CreateTemp(t.TempDir(), "rendered")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	stdout := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = stdout }()
	if err := executeKsync(t, strings.Fields(line)[1:]...); err != nil {
		t.Fatalf("quickstart must render without a cluster: %v", err)
	}
	rendered, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rendered), "kind: ConfigMap") || !strings.Contains(string(rendered), "greeting: hello") || !strings.Contains(string(rendered), "namespace: default") {
		t.Fatalf("quickstart must print the shop ConfigMap in default with its greeting, got:\n%s", rendered)
	}
}

func TestGettingStartedLinks(t *testing.T) {
	t.Chdir("../..")
	link := regexp.MustCompile(`\]\(([^)]+)\)`)
	for _, page := range []string{"README.md", "docs/quickstart.md", "docs/install.md", "docs/manual.md"} {
		text, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range link.FindAllStringSubmatch(string(text), -1) {
			path, anchor, _ := strings.Cut(m[1], "#")
			target := filepath.Join(filepath.Dir(page), path)
			if repoPath, ok := strings.CutPrefix(m[1], "https://github.com/motoki317/ksync/blob/main/"); ok {
				target = repoPath
			} else if strings.Contains(m[1], "://") {
				continue
			}
			if anchor != "" {
				contents, err := os.ReadFile(target)
				if err != nil {
					t.Fatal(err)
				}
				headings := regexp.MustCompile(`(?m)^## (.+)$`).FindAllStringSubmatch(string(contents), -1)
				found := false
				for _, h := range headings {
					if strings.ReplaceAll(strings.ToLower(h[1]), " ", "-") == anchor {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("%s: missing heading for %s", page, m[1])
				}
			} else if _, err := os.Stat(target); err != nil {
				t.Errorf("%s: broken link to %s: %v", page, m[1], err)
			}
		}
	}
}
