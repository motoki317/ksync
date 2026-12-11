package render

import (
	"fmt"
	"regexp"
	"strings"
)

// Keep the raw render error available to verbose output and errors.Is/As.
type helmRenderError struct {
	msg string
	raw error
}

func (e *helmRenderError) Error() string { return e.msg }
func (e *helmRenderError) Unwrap() error { return e.raw }

// Kustomize asks whether Helm is installed even when its wrapper ran. Strip that
// suffix and its command environment so readers see Helm’s stderr.
var helmExecNoise = regexp.MustCompile(`: unable to run: '.*' with env=\[.*\] \(is '.*' installed\?\): exit status \d+`)

var missingCRD = regexp.MustCompile(`no matches for kind "([^"]+)" in version "([^"]+)"`)

func cleanRenderError(err error) error {
	s := err.Error()
	loc := helmExecNoise.FindStringIndex(s)
	if loc == nil {
		return err
	}
	helmStderr := strings.TrimSpace(s[:loc[0]])
	if helmStderr == "" {
		return err
	}
	return &helmRenderError{msg: actionableRenderMessage(helmStderr), raw: err}
}

func actionableRenderMessage(helmStderr string) string {
	// A missing CRD and an unsupported built-in API version produce the same Helm error.
	if m := missingCRD.FindStringSubmatch(helmStderr); m != nil {
		return fmt.Sprintf(
			"cluster cannot map %s (%s).\n"+
				"fix: if this app's chart bundles the CRD, set `clientRender: true` to render its custom resources before the CRD exists; "+
				"if the CRD comes from another app, install it first (apply the base layer); "+
				"or render without a cluster: --offline-render",
			m[1], m[2])
	}
	return helmStderr
}
