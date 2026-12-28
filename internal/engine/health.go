package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/health"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	customizations "github.com/argoproj/argo-cd/v3/resource_customizations"
	lua "github.com/yuin/gopher-lua"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	luajson "layeh.com/gopher-json"
)

type argoHealth struct{}

var resourceHealth argoHealth

var wildcardHealthDirs = sync.OnceValues(func() ([]string, error) {
	files, err := fs.Glob(customizations.Embedded, "*/*/health.lua")
	var dirs []string
	for _, file := range files {
		if dir := path.Dir(file); strings.Contains(dir, "_") {
			dirs = append(dirs, dir)
		}
	}
	return dirs, err
})

func healthScript(gk schema.GroupKind) ([]byte, error) {
	key := path.Join(gk.Group, gk.Kind)
	script, err := customizations.Embedded.ReadFile(key + "/health.lua")
	if !errors.Is(err, fs.ErrNotExist) {
		return script, err
	}
	dirs, err := wildcardHealthDirs()
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		match, err := path.Match(strings.ReplaceAll(dir, "_", "*"), key)
		if err != nil {
			return nil, err
		}
		if match {
			return customizations.Embedded.ReadFile(dir + "/health.lua")
		}
	}
	return nil, nil
}

func (argoHealth) GetResourceHealth(obj *unstructured.Unstructured) (*health.HealthStatus, error) {
	script, err := healthScript(obj.GroupVersionKind().GroupKind())
	if err != nil || len(script) == 0 {
		return nil, err
	}
	l := lua.NewState()
	defer l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	l.SetContext(ctx)
	fields := obj.Object
	if kube.IsCRD(obj) {
		// The CRD script reads only metadata and status. Converting the schema dominates health polls.
		fields = maps.Clone(fields)
		delete(fields, "spec")
	}
	// Live objects contain int64 fields that DecodeValue would turn into nil.
	data, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	value, err := luajson.Decode(l, data)
	if err != nil {
		return nil, err
	}
	l.SetGlobal("obj", value)
	if err := l.DoString(string(script)); err != nil {
		if apiErr, ok := errors.AsType[*lua.ApiError](err); ok && apiErr.Type == lua.ApiErrorRun {
			apiErr.StackTrace = ""
		}
		return nil, err
	}
	result := l.Get(-1)
	if result == lua.LNil {
		return nil, nil
	}
	if result.Type() != lua.LTTable {
		return nil, fmt.Errorf("expected Lua health table, got %s", result.Type())
	}
	data, err = luajson.Encode(result)
	if err != nil {
		return nil, err
	}
	var h health.HealthStatus
	if string(data) == "[]" {
		return &h, nil
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return nil, err
	}
	switch h.Status {
	case health.HealthStatusUnknown, health.HealthStatusProgressing, health.HealthStatusSuspended, health.HealthStatusHealthy, health.HealthStatusDegraded, health.HealthStatusMissing:
		return &h, nil
	default:
		return &health.HealthStatus{Status: health.HealthStatusUnknown, Message: "Lua returned an invalid health status"}, nil
	}
}
