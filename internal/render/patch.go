package render

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"sigs.k8s.io/kustomize/api/filters/patchjson6902"
	"sigs.k8s.io/kustomize/api/resource"

	"github.com/motoki317/ksync/internal/config"
)

// NewVarLookup uses the environment for patch variables, except that ${KSYNC_WORKDIR}
// always names the config directory. Missing variables return ok=false.
func NewVarLookup(workdir string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		if name == "KSYNC_WORKDIR" {
			return workdir, true
		}
		return os.LookupEnv(name)
	}
}

// ApplyPatches updates YAML and Objects before image injection. Discard the Result on
// error: RFC 6902 applies one patch atomically but does not roll back earlier patches.
func (res *Result) ApplyPatches(patches []config.Patch, lookup func(string) (string, bool)) error {
	if len(patches) == 0 {
		return nil
	}
	for _, p := range patches {
		body, err := expandPatchValues(p.Patch, lookup)
		if err != nil {
			return fmt.Errorf("patch %s: %w", targetString(p.Target), err)
		}
		matches := matchTarget(res.resMap.Resources(), p.Target)
		if len(matches) != 1 {
			return fmt.Errorf("patch target %s matched %d rendered objects, need exactly 1", targetString(p.Target), len(matches))
		}
		if err := matches[0].ApplyFilter(patchjson6902.Filter{Patch: body}); err != nil {
			return fmt.Errorf("applying patch to %s: %w", targetString(p.Target), err)
		}
	}
	objs, err := objectsFromResMap(res.resMap)
	if err != nil {
		return err
	}
	res.Objects = objs
	return nil
}

// Use literal equality: kustomize selectors treat dotted groups as regular expressions.
// An empty group, version or namespace leaves that field unconstrained.
func matchTarget(rs []*resource.Resource, t config.PatchTarget) []*resource.Resource {
	var out []*resource.Resource
	for _, r := range rs {
		gvk := r.GetGvk()
		if t.Kind != gvk.Kind || t.Name != r.GetName() {
			continue
		}
		if t.Group != "" && t.Group != gvk.Group {
			continue
		}
		if t.Version != "" && t.Version != gvk.Version {
			continue
		}
		if t.Namespace != "" && t.Namespace != r.GetNamespace() {
			continue
		}
		out = append(out, r)
	}
	return out
}

func targetString(t config.PatchTarget) string {
	id := t.Kind
	if gv := strings.Trim(t.Group+"/"+t.Version, "/"); gv != "" {
		id = gv + "/" + t.Kind
	}
	id += "/" + t.Name
	if t.Namespace != "" {
		id += " in " + t.Namespace
	}
	return id
}

func expandPatchValues(patch string, lookup func(string) (string, bool)) (string, error) {
	ops, err := config.DecodePatchOps(patch)
	if err != nil {
		return "", err
	}
	for _, op := range ops {
		raw, ok := op["value"]
		if !ok {
			continue
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", err
		}
		ev, err := expandAny(v, lookup)
		if err != nil {
			return "", err
		}
		nb, err := json.Marshal(ev)
		if err != nil {
			return "", err
		}
		op["value"] = nb
	}
	out, err := json.Marshal(ops)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func expandAny(v any, lookup func(string) (string, bool)) (any, error) {
	switch t := v.(type) {
	case string:
		return expandVars(t, lookup)
	case []any:
		for i := range t {
			ev, err := expandAny(t[i], lookup)
			if err != nil {
				return nil, err
			}
			t[i] = ev
		}
		return t, nil
	case map[string]any:
		for k := range t {
			ev, err := expandAny(t[k], lookup)
			if err != nil {
				return nil, err
			}
			t[k] = ev
		}
		return t, nil
	default:
		return v, nil
	}
}

// Only ${NAME}, ${NAME:-default} and $$ expand. Missing names need a default.
// As in POSIX, :- covers empty values too. Defaults are literal and end at the first }.
func expandVars(s string, lookup func(string) (string, bool)) (string, error) {
	if !strings.ContainsRune(s, '$') {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '$' {
			b.WriteByte(s[i])
			i++
			continue
		}
		switch {
		case i+1 < len(s) && s[i+1] == '$':
			b.WriteByte('$')
			i += 2
		case i+1 < len(s) && s[i+1] == '{':
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				return "", fmt.Errorf("unterminated ${...} in %q", s)
			}
			name, def, hasDefault := strings.Cut(s[i+2:i+2+end], ":-")
			if name == "" {
				return "", fmt.Errorf("empty variable name in ${%s}", s[i+2:i+2+end])
			}
			val, ok := lookup(name)
			switch {
			case ok && val != "":
				b.WriteString(val)
			case hasDefault:
				b.WriteString(def)
			case !ok:
				return "", fmt.Errorf("undefined variable ${%s}", name)
			default:
				b.WriteString(val)
			}
			i += 2 + end + 1
		default:
			b.WriteByte('$')
			i++
		}
	}
	return b.String(), nil
}
