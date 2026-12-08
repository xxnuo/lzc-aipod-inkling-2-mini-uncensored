package lpk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"inkling2-mini-deployer/internal/config"
)

func TestMemoryReleaseCoversOnlyTheDeficit(t *testing.T) {
	const gib = int64(1 << 30)
	status := HostProcessStatus{Services: map[string]HostServiceStatus{
		"hy-mt2": {MemoryUsage: uint64(5 * gib)},
		"mtrans": {MemoryUsage: uint64(2 * gib)},
		"jtop":   {MemoryUsage: uint64(10 * gib)},
	}}
	for _, target := range []string{config.TargetThor, config.TargetOrinJP7} {
		required := ComputeMemoryBudget(target, 128*gib, config.MinContextLength, nil).RequiredBytes
		for _, tc := range []struct {
			name    string
			deficit int64
			want    []string
			blocked bool
		}{
			{"enough", 0, nil, false},
			{"one byte", 1, []string{"mtrans"}, false},
			{"larger service", 4 * gib, []string{"hy-mt2"}, false},
			{"both necessary", 6 * gib, []string{"hy-mt2", "mtrans"}, false},
			{"insufficient reclaim", 8 * gib, nil, true},
		} {
			t.Run(target+"/"+tc.name, func(t *testing.T) {
				resources := HostDeviceResources{MemoryTotalBytes: 128 * gib, MemoryAvailableBytes: required - tc.deficit}
				got := assessMemoryAndProcesses(target, resources, status, config.MinContextLength, nil)
				if !reflect.DeepEqual(got.ProtectedStopIDs, tc.want) {
					t.Fatalf("stop IDs = %v, want %v", got.ProtectedStopIDs, tc.want)
				}
				if got.memoryUnavailableWithoutModelStops() != tc.blocked {
					t.Fatalf("unexpected memory assessment: %+v", got)
				}
			})
		}
	}
}

func TestMemoryReleaseIncludesExistingAndMeasuredOllamaOnly(t *testing.T) {
	const gib = int64(1 << 30)
	required := ComputeMemoryBudget(config.TargetThor, 128*gib, config.MinContextLength, nil).RequiredBytes
	resources := HostDeviceResources{MemoryTotalBytes: 128 * gib, MemoryAvailableBytes: required - 3*gib}
	status := HostProcessStatus{
		Services: map[string]HostServiceStatus{
			config.DefaultServiceName: {MemoryUsage: uint64(2 * gib)},
			"qwen-unknown":            {},
		},
		OllamaPs: []HostOllamaProcess{{PackageID: "ollama:small", MemoryUsage: uint64(gib)}},
	}
	got := assessMemoryAndProcesses(config.TargetThor, resources, status, config.MinContextLength, nil)
	if !reflect.DeepEqual(got.ProtectedStopIDs, []string{"ollama:small"}) ||
		!reflect.DeepEqual(got.ExistingStopIDs, []string{config.DefaultServiceName}) {
		t.Fatalf("unexpected selection: %+v", got)
	}
	status.OllamaPs = nil
	got = assessMemoryAndProcesses(config.TargetThor, resources, status, config.MinContextLength, nil)
	if !got.memoryUnavailableWithoutModelStops() || len(got.ProtectedStopIDs) != 0 {
		t.Fatalf("unmeasured memory must not authorize stopping services: %+v", got)
	}
}

func TestStartupStopsOnlyConfirmedSufficientServices(t *testing.T) {
	const gib = int64(1 << 30)
	for _, tc := range []struct {
		name     string
		deficit  int64
		approved []string
		want     []string
		wantErr  bool
	}{
		{"minimal stop", 1, []string{"hy-mt2", "mtrans"}, []string{"mtrans"}, false},
		{"memory recovered", 0, []string{"hy-mt2", "mtrans"}, nil, false},
		{"insufficient reclaim", 8 * gib, []string{"hy-mt2", "mtrans"}, nil, true},
		{"changed approval", 1, []string{"hy-mt2"}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var required int64
			var stopped []string
			status := HostProcessStatus{Services: map[string]HostServiceStatus{
				"hy-mt2": {MemoryUsage: uint64(5 * gib)},
				"mtrans": {MemoryUsage: uint64(2 * gib)},
			}}
			host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/resources"):
					available := required - tc.deficit
					if len(stopped) > 0 {
						available = required
					}
					writeJSON(w, http.StatusOK, HostDeviceResources{MemoryTotalBytes: 128 * gib, MemoryAvailableBytes: available})
				case strings.HasSuffix(r.URL.Path, "/process/status"):
					writeJSON(w, http.StatusOK, status)
				case strings.HasSuffix(r.URL.Path, "/capabilities"):
					writeJSON(w, http.StatusOK, map[string]any{"capabilities": map[string]bool{"selectiveProcessStop": true}})
				case strings.HasSuffix(r.URL.Path, "/process/stop"):
					var body ProcessStopRequest
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					stopped = body.PackageIDs
					for _, id := range stopped {
						delete(status.Services, id)
					}
					writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer host.Close()
			server, err := NewServer(host.URL, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			required = ComputeMemoryBudget(config.TargetThor, 128*gib, config.MinContextLength, server.manifests).RequiredBytes
			record := DeploymentRecord{
				ID: "test", SerialNumber: "thor", UserID: "user", StopProtected: true, ProtectedProcessIDs: tc.approved,
			}
			_, err = server.switchResourcesBeforeStart(context.Background(), record, config.TargetThor, deploymentSettings{ContextLength: config.MinContextLength})
			if (err != nil) != tc.wantErr {
				t.Fatalf("unexpected startup error: %v", err)
			}
			if !reflect.DeepEqual(stopped, tc.want) {
				t.Fatalf("stopped %v, want %v", stopped, tc.want)
			}
		})
	}
}
