package config

import (
	"reflect"
	"testing"
)

func boolForSnapshotTest(value bool) *bool { return &value }

func assertSnapshotStorageDisjoint(t *testing.T, live, snapshot reflect.Value, path string) {
	t.Helper()
	if live.Kind() == reflect.Interface {
		if live.IsNil() {
			return
		}
		assertSnapshotStorageDisjoint(t, live.Elem(), snapshot.Elem(), path)
		return
	}
	if live.Kind() == reflect.Ptr {
		if live.IsNil() {
			return
		}
		if snapshot.IsNil() || live.Pointer() == snapshot.Pointer() {
			t.Errorf("%s aliases live configuration", path)
			return
		}
		assertSnapshotStorageDisjoint(t, live.Elem(), snapshot.Elem(), path)
		return
	}
	switch live.Kind() {
	case reflect.Struct:
		for i := 0; i < live.NumField(); i++ {
			if live.Type().Field(i).PkgPath != "" {
				continue // 未导出字段（含互斥锁）不属于配置数据快照。
			}
			assertSnapshotStorageDisjoint(t, live.Field(i), snapshot.Field(i), path+"."+live.Type().Field(i).Name)
		}
	case reflect.Slice:
		if live.IsNil() {
			return
		}
		if snapshot.IsNil() || live.Pointer() == snapshot.Pointer() {
			t.Errorf("%s aliases live slice storage", path)
			return
		}
		for i := 0; i < live.Len(); i++ {
			assertSnapshotStorageDisjoint(t, live.Index(i), snapshot.Index(i), path+"["+string(rune('0'+i))+"]")
		}
	case reflect.Map:
		if !live.IsNil() {
			t.Errorf("%s introduces a map that requires an explicit deep-copy implementation", path)
		}
	}
}

func TestConfigSnapshotDeepCopiesAllReferenceFields(t *testing.T) {
	cfg := Default()
	cfg.Daemon.TrustedWorkloads = []TrustedWorkloadEntry{{PublisherKey: "publisher", ArtifactHash: "artifact"}}
	cfg.LLM.Tools = boolForSnapshotTest(true)
	cfg.MultiLLM.Providers = []MultiLLMProvider{{
		Name: "primary", Model: "model", AllowedFor: []string{"Plan"}, Tools: boolForSnapshotTest(true),
	}}

	snapshot := cfg.Snapshot()
	assertSnapshotStorageDisjoint(t, reflect.ValueOf(cfg), reflect.ValueOf(snapshot), "Config")

	*snapshot.LLM.Tools = false
	*snapshot.MultiLLM.Providers[0].Tools = false
	snapshot.Daemon.TrustedWorkloads[0].PublisherKey = "changed"
	snapshot.MultiLLM.Providers[0].AllowedFor[0] = "changed"

	if !*cfg.LLM.Tools || !*cfg.MultiLLM.Providers[0].Tools {
		t.Error("snapshot mutation changed live Tools pointers")
	}
	if got := cfg.Daemon.TrustedWorkloads[0].PublisherKey; got != "publisher" {
		t.Errorf("snapshot mutation changed live workload publisher to %q", got)
	}
	if got := cfg.MultiLLM.Providers[0].AllowedFor[0]; got != "Plan" {
		t.Errorf("snapshot mutation changed live AllowedFor to %q", got)
	}

	*cfg.LLM.Tools = true
	*cfg.MultiLLM.Providers[0].Tools = true
	cfg.Daemon.TrustedWorkloads[0].PublisherKey = "original"
	cfg.MultiLLM.Providers[0].AllowedFor[0] = "original"
	if *snapshot.LLM.Tools || *snapshot.MultiLLM.Providers[0].Tools {
		t.Error("live mutation changed snapshot Tools pointers")
	}
	if got := snapshot.Daemon.TrustedWorkloads[0].PublisherKey; got != "changed" {
		t.Errorf("live mutation changed snapshot workload publisher to %q", got)
	}
	if got := snapshot.MultiLLM.Providers[0].AllowedFor[0]; got != "changed" {
		t.Errorf("live mutation changed snapshot AllowedFor to %q", got)
	}
}
