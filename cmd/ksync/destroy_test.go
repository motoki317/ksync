package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/engine"
)

func TestDestroyApps_PrunesEachWithAllowEmptyInOrder(t *testing.T) {
	apps := []config.App{{Name: "db"}, {Name: "api-b", Needs: []string{"db"}}}
	var order []string
	var opts []engine.SyncOptions
	sync := func(_ context.Context, app string, o engine.SyncOptions) (engine.Outcome, error) {
		order = append(order, app)
		opts = append(opts, o)
		return engine.Outcome{}, nil
	}
	var reported []string
	report := func(app string, _ engine.Outcome, _ time.Duration) {
		reported = append(reported, app)
	}
	if err := destroyApps(context.Background(), apps, 0, sync, report); err != nil {
		t.Fatalf("destroyApps: %v", err)
	}
	for i, o := range opts {
		if !o.Prune || !o.AllowEmpty || !o.FailFast {
			t.Errorf("app %s: SyncOptions = %+v, want Prune && AllowEmpty && FailFast", order[i], o)
		}
	}
	if got := strings.Join(order, ","); got != "api-b,db" {
		t.Errorf("destroy dependents before their needs: got %q, want api-b,db", got)
	}
	if got := strings.Join(reported, ","); got != "api-b,db" {
		t.Errorf("reported = %q, want every app reported", got)
	}
}

func TestDestroyApps_StopsAndNamesAppOnError(t *testing.T) {
	apps := []config.App{{Name: "db"}, {Name: "api-b", Needs: []string{"db"}}}
	calls := 0
	sync := func(_ context.Context, _ string, _ engine.SyncOptions) (engine.Outcome, error) {
		calls++
		return engine.Outcome{}, errors.New("boom")
	}
	err := destroyApps(context.Background(), apps, 0, sync, func(string, engine.Outcome, time.Duration) {})
	if err == nil {
		t.Fatal("destroyApps succeeded, want an error")
	}
	if calls != 1 {
		t.Errorf("sync called %d times, want 1 (stop on first failure)", calls)
	}
	if !strings.Contains(err.Error(), "api-b") {
		t.Errorf("error %q should name the failing app", err)
	}
}
