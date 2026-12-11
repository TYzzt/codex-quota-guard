package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestQuotaThresholds(t *testing.T) {
	now := time.Unix(2000000000, 0)
	for _, tc := range []struct {
		name       string
		five, week float64
		blocked    bool
		retry      int
	}{
		{"below", 94.99, 97.99, false, 0},
		{"five boundary", 95, 0, true, 100},
		{"weekly boundary", 0, 98, true, 200},
		{"both", 100, 100, true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := quota{FiveHour: &window{Used: tc.five, ResetAt: now.Unix() + 100}, Weekly: &window{Used: tc.week, ResetAt: now.Unix() + 200}}
			reason, retry := quotaBlock(q, defaultConfig(), now)
			if (reason != "") != tc.blocked || retry != tc.retry {
				t.Fatalf("reason=%q retry=%d", reason, retry)
			}
		})
	}
}

func TestQuotaParsing(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"normal", `{"rate_limit":{"primary_window":{"used_percent":95,"limit_window_seconds":18000,"reset_at":2000000100},"secondary_window":{"used_percent":12,"limit_window_seconds":604800,"reset_at":2000000200}}}`, true},
		{"weekly is primary", `{"rate_limit":{"primary_window":{"used_percent":98,"limit_window_seconds":604800,"reset_at":2000000200},"secondary_window":{"used_percent":2,"limit_window_seconds":18000,"reset_at":2000000100}}}`, true},
		{"one window", `{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_at":2000000100}}}`, true},
		{"missing usage", `{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"reset_at":2000000100}}}`, false},
		{"missing reset", `{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":18000}}}`, false},
		{"bad duration", `{"rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":60,"reset_at":2000000100}}}`, false},
		{"no quota", `{}`, false},
		{"bad json", `<html>denied</html>`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, err := parseQuota([]byte(tc.raw))
			if (err == nil) != tc.valid {
				t.Fatalf("quota=%+v err=%v", q, err)
			}
			if tc.name == "weekly is primary" && (q.Weekly.Used != 98 || q.FiveHour.Used != 2) {
				t.Fatal("windows were assigned by position")
			}
		})
	}
}

type fakeHost struct {
	used     float64
	provider string
	broken   bool
	probes   atomic.Int32
}

func (f *fakeHost) call(method string, request, result any) error {
	var value any
	switch method {
	case "host.auth.list":
		value = map[string]any{"files": []map[string]any{{"auth_index": "test", "type": f.provider}}}
	case "host.auth.get":
		value = map[string]any{"json": map[string]any{"access_token": "test-token", "account_id": "test-account"}}
	case "host.http.operation_open":
		value = map[string]string{"operation_id": "test-operation"}
	case "host.http.do":
		f.probes.Add(1)
		if f.broken {
			return errors.New("secret-token should never be displayed")
		}
		req := request.(map[string]any)
		if req["url"] != usageURL {
			return fmt.Errorf("unexpected upstream URL")
		}
		body := []byte(fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":%g,"limit_window_seconds":18000,"reset_at":2000000100},"secondary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_at":2000001000}}}`, f.used))
		value = map[string]any{"StatusCode": 200, "Body": body}
	default:
		return fmt.Errorf("unexpected callback %s", method)
	}
	raw, _ := json.Marshal(value)
	return json.Unmarshal(raw, result)
}

func requestForTest() interceptRequest {
	return interceptRequest{ToFormat: "codex", Metadata: map[string]any{"selected_auth_index": "test"}, HostCallbackID: "callback"}
}

func TestInterceptionCacheFailureAndReset(t *testing.T) {
	f := &fakeHost{used: 95, provider: "codex"}
	g := newGuard(f.call)
	now := time.Unix(2000000000, 0)
	g.now = func() time.Time { return now }
	resp := g.intercept(requestForTest())
	if !resp.Terminate || resp.StatusCode != 429 || resp.TerminateScope != "credential" {
		t.Fatalf("unexpected response %+v", resp)
	}
	// Concurrent requests share one probe while the snapshot is current.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); g.intercept(requestForTest()) }()
	}
	wg.Wait()
	if f.probes.Load() != 1 {
		t.Fatalf("probes=%d", f.probes.Load())
	}
	f.broken = true
	now = now.Add(15 * time.Second)
	resp = g.intercept(requestForTest())
	if !resp.Terminate || resp.StatusCode != 503 || strings.Contains(string(resp.ResponseBody), "secret-token") {
		t.Fatalf("bad failure handling: %+v", resp)
	}
	f.broken, f.used = false, 0
	now = now.Add(15 * time.Second)
	if g.intercept(requestForTest()).Terminate {
		t.Fatal("fresh quota did not restore the credential")
	}
	// Crossing reset forces a probe even when the cache would otherwise be fresh.
	a := g.account("test")
	a.mu.Lock()
	a.checked = time.Unix(2000000099, 0)
	a.quota.FiveHour.ResetAt = 2000000100
	a.mu.Unlock()
	now = time.Unix(2000000101, 0)
	before := f.probes.Load()
	g.intercept(requestForTest())
	if f.probes.Load() != before+1 {
		t.Fatal("reset reused a stale quota snapshot")
	}
}

func TestOtherProvidersAndMissingIdentity(t *testing.T) {
	f := &fakeHost{provider: "copilot"}
	g := newGuard(f.call)
	if g.intercept(requestForTest()).Terminate || f.probes.Load() != 0 {
		t.Fatal("non-Codex provider was affected")
	}
	if g.intercept(interceptRequest{ToFormat: "claude"}).Terminate {
		t.Fatal("non-Codex protocol was affected")
	}
	if !g.intercept(interceptRequest{ToFormat: "codex"}).Terminate {
		t.Fatal("missing credential identity failed open")
	}
	if (authEntry{Provider: "codex", RuntimeOnly: true}).isCodex() {
		t.Fatal("API-key credentials must not use OAuth quota checks")
	}
}

func TestConfigurationValidationAndHotUpdate(t *testing.T) {
	f := &fakeHost{used: 94, provider: "codex"}
	g := newGuard(f.call)
	if g.intercept(requestForTest()).Terminate {
		t.Fatal("default threshold rejected usage below 95")
	}
	for _, tc := range []struct {
		yaml  string
		valid bool
	}{
		{"five_hour_used_percent: 90\nweekly_used_percent: 97\nrefresh_seconds: 5\n", true},
		{"five_hour_used_percent: 0\n", false},
		{"weekly_used_percent: 101\n", false},
		{"five_hour_used_percent: .nan\n", false},
		{"refresh_seconds: 0\n", false},
	} {
		raw, _ := json.Marshal(map[string]any{"config_yaml": []byte(tc.yaml)})
		if err := g.configure(raw); (err == nil) != tc.valid {
			t.Fatalf("config %q: %v", tc.yaml, err)
		}
	}
	if !g.intercept(requestForTest()).Terminate {
		t.Fatal("new threshold did not apply to the cached snapshot")
	}
}
