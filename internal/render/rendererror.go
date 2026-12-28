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

func cleanRenderError(err error, helmLookup bool) error {
	s := err.Error()
	loc := helmExecNoise.FindStringIndex(s)
	if loc == nil {
		return err
	}
	helmStderr := strings.TrimSpace(s[:loc[0]])
	if helmStderr == "" {
		return err
	}
	if helmLookup {
		if m := missingCRD.FindStringSubmatch(helmStderr); m != nil {
			helmStderr = fmt.Sprintf("cluster cannot map %s (%s). Remove `helmLookup: true` or install the CRD first.", m[1], m[2])
		}
	}
	return &helmRenderError{msg: helmStderr, raw: err}
}
