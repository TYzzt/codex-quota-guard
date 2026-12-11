package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const pluginID = "codex-quota-guard"
const version = "0.1.0"
const usageURL = "https://chatgpt.com/backend-api/wham/usage"

type config struct {
	FiveHour float64 `yaml:"five_hour_used_percent" json:"five_hour_used_percent"`
	Weekly   float64 `yaml:"weekly_used_percent" json:"weekly_used_percent"`
	Refresh  int     `yaml:"refresh_seconds" json:"refresh_seconds"`
}

func defaultConfig() config { return config{FiveHour: 95, Weekly: 98, Refresh: 15} }

type hostCaller func(method string, request any, result any) error

type guard struct {
	mu       sync.Mutex
	config   config
	accounts map[string]*account
	call     hostCaller
	now      func() time.Time
}

type account struct {
	mu       sync.Mutex
	checked  time.Time
	notCodex bool
	quota    quota
	err      string
}

type window struct {
	Used    float64 `json:"used_percent"`
	ResetAt int64   `json:"reset_at"`
}

type quota struct {
	FiveHour *window `json:"five_hour,omitempty"`
	Weekly   *window `json:"weekly,omitempty"`
}

type authEntry struct {
	Index       string `json:"auth_index"`
	Provider    string `json:"provider"`
	Type        string `json:"type"`
	Disabled    bool   `json:"disabled"`
	RuntimeOnly bool   `json:"runtime_only"`
}

func (a authEntry) isCodex() bool {
	return !a.RuntimeOnly && (strings.EqualFold(a.Provider, "codex") || strings.EqualFold(a.Type, "codex"))
}

type interceptRequest struct {
	ToFormat       string
	Metadata       map[string]any
	HostCallbackID string `json:"host_callback_id"`
}

type interceptResponse struct {
	Terminate       bool        `json:",omitempty"`
	TerminateScope  string      `json:",omitempty"`
	StatusCode      int         `json:",omitempty"`
	ResponseHeaders http.Header `json:",omitempty"`
	ResponseBody    []byte      `json:",omitempty"`
}

type managementRequest struct {
	Method         string
	Path           string
	Query          url.Values
	HostCallbackID string `json:"host_callback_id"`
}

type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

type accountStatus struct {
	Index      string    `json:"auth_index"`
	CheckedAt  time.Time `json:"checked_at"`
	Quota      quota     `json:"quota"`
	Blocked    bool      `json:"blocked"`
	Reason     string    `json:"reason,omitempty"`
	LastError  string    `json:"last_error,omitempty"`
	NeedsProbe bool      `json:"needs_probe"`
}

func newGuard(call hostCaller) *guard {
	return &guard{config: defaultConfig(), accounts: make(map[string]*account), call: call, now: time.Now}
}

func (g *guard) settings() config {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.config
}

func (g *guard) account(index string) *account {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.accounts[index] == nil {
		g.accounts[index] = &account{}
	}
	return g.accounts[index]
}

func (g *guard) configure(raw []byte) error {
	var req struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return errors.New("invalid plugin configuration envelope")
	}
	cfg := defaultConfig()
	if err := yaml.Unmarshal(req.ConfigYAML, &cfg); err != nil {
		return errors.New("invalid plugin configuration YAML")
	}
	for _, threshold := range []float64{cfg.FiveHour, cfg.Weekly} {
		if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold <= 0 || threshold > 100 {
			return errors.New("usage thresholds must be greater than 0 and at most 100")
		}
	}
	if cfg.Refresh < 1 || cfg.Refresh > 300 {
		return errors.New("refresh_seconds must be between 1 and 300")
	}
	g.mu.Lock()
	g.config = cfg
	g.mu.Unlock()
	return nil
}

func registration() any {
	return map[string]any{
		"schema_version": 12,
		"metadata": map[string]any{
			"Name": pluginID, "Version": version, "Author": "TYzzt",
			"GitHubRepository": "https://github.com/TYzzt/codex-quota-guard",
			"ConfigFields": []map[string]any{
				{"Name": "five_hour_used_percent", "Type": "number", "Default": 95, "Description": "5 小时已用额度阈值（%），达到即暂停此账号的后续请求。"},
				{"Name": "weekly_used_percent", "Type": "number", "Default": 98, "Description": "每周已用额度阈值（%），达到即暂停此账号的后续请求。"},
				{"Name": "refresh_seconds", "Type": "integer", "Default": 15, "Description": "额度缓存秒数（1–300）。查询失败时暂停对应账号，重试成功后恢复。"},
			},
		},
		"capabilities": map[string]bool{
			"request_interceptor":                  true,
			"request_interceptor_omit_body_before": true,
			"request_interceptor_omit_body_after":  true,
			"management_api":                       true,
		},
	}
}

func (g *guard) handle(method string, raw []byte) (any, error) {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		if err := g.configure(raw); err != nil {
			return nil, err
		}
		return registration(), nil
	case "request.intercept_before":
		return interceptResponse{}, nil
	case "request.intercept_after":
		var req interceptRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, errors.New("invalid request interception envelope")
		}
		return g.intercept(req), nil
	case "management.register":
		var req struct{ BasePath string }
		if err := json.Unmarshal(raw, &req); err != nil || req.BasePath == "" {
			return nil, errors.New("management base path is required")
		}
		return map[string]any{"routes": []map[string]string{{"Method": "GET", "Path": strings.TrimRight(req.BasePath, "/") + "/plugins/" + pluginID + "/status"}}}, nil
	case "management.handle":
		var req managementRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, errors.New("invalid management request")
		}
		return g.status(req), nil
	default:
		return nil, fmt.Errorf("unsupported method: %s", method)
	}
}

func denied(status int, code, message string, retry int) interceptResponse {
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"type": code, "code": code, "message": message}})
	return interceptResponse{
		Terminate: true, TerminateScope: "credential", StatusCode: status,
		ResponseHeaders: http.Header{"Content-Type": {"application/json"}, "Retry-After": {fmt.Sprint(retry)}},
		ResponseBody:    body,
	}
}

func (g *guard) intercept(req interceptRequest) interceptResponse {
	if !strings.EqualFold(req.ToFormat, "codex") {
		return interceptResponse{}
	}
	index, _ := req.Metadata["selected_auth_index"].(string)
	if index == "" {
		return denied(503, "codex_quota_unknown", "Cannot verify Codex quota: credential index is missing.", 15)
	}
	cfg := g.settings()
	a := g.account(index)
	a.mu.Lock()
	defer a.mu.Unlock()
	g.refreshLocked(a, index, req.HostCallbackID, cfg, false)
	if a.notCodex {
		return interceptResponse{}
	}
	if a.err != "" {
		return denied(503, "codex_quota_unknown", "Codex quota could not be verified; this credential is temporarily paused.", cfg.Refresh)
	}
	if reason, retry := quotaBlock(a.quota, cfg, g.now()); reason != "" {
		return denied(429, "codex_quota_guard", reason, retry)
	}
	return interceptResponse{}
}

// A cached quota is never reused past a window reset: resumption requires a fresh probe.
func needsProbe(a *account, now time.Time, cfg config) bool {
	if a.checked.IsZero() || now.Before(a.checked) || now.Sub(a.checked) >= time.Duration(cfg.Refresh)*time.Second {
		return true
	}
	if a.notCodex || a.err != "" {
		return false
	}
	for _, w := range []*window{a.quota.FiveHour, a.quota.Weekly} {
		if w != nil && w.ResetAt > a.checked.Unix() && w.ResetAt <= now.Unix() {
			return true
		}
	}
	return false
}

func quotaBlock(q quota, cfg config, now time.Time) (string, int) {
	var reasons []string
	var retry int64
	for _, item := range []struct {
		name      string
		w         *window
		threshold float64
	}{{"5-hour", q.FiveHour, cfg.FiveHour}, {"weekly", q.Weekly, cfg.Weekly}} {
		if item.w == nil || item.w.Used < item.threshold {
			continue
		}
		reasons = append(reasons, fmt.Sprintf("%s Codex usage %.2f%% reached the %.2f%% guard threshold", item.name, item.w.Used, item.threshold))
		if remaining := item.w.ResetAt - now.Unix(); remaining > retry {
			retry = remaining
		}
	}
	if len(reasons) == 0 {
		return "", 0
	}
	if retry < 1 {
		retry = int64(cfg.Refresh)
	}
	return strings.Join(reasons, "; "), int(retry)
}

func (g *guard) refreshLocked(a *account, index, callbackID string, cfg config, force bool) {
	if !force && !needsProbe(a, g.now(), cfg) {
		return
	}
	var list struct {
		Files []authEntry `json:"files"`
	}
	if err := g.call("host.auth.list", struct{}{}, &list); err != nil {
		a.err = "Could not list credentials."
		a.checked = g.now()
		return
	}
	var found *authEntry
	for i := range list.Files {
		if list.Files[i].Index == index {
			found = &list.Files[i]
			break
		}
	}
	a.notCodex = found != nil && !found.isCodex()
	if a.notCodex {
		a.err = ""
		a.checked = g.now()
		return
	}
	if found == nil || found.Disabled {
		a.err = "Credential is missing or disabled."
		a.checked = g.now()
		return
	}
	q, err := g.probe(index, callbackID)
	a.checked = g.now()
	if err != nil {
		a.err = err.Error()
		return
	}
	a.quota, a.err = q, ""
}

func (g *guard) probe(index, callbackID string) (quota, error) {
	var auth struct {
		JSON json.RawMessage `json:"json"`
	}
	if err := g.call("host.auth.get", map[string]string{"auth_index": index}, &auth); err != nil {
		return quota{}, errors.New("Could not read the selected credential.")
	}
	var token struct {
		AccessToken string `json:"access_token"`
		AccountID   string `json:"account_id"`
	}
	if err := json.Unmarshal(auth.JSON, &token); err != nil || token.AccessToken == "" {
		return quota{}, errors.New("OAuth access token is unavailable.")
	}
	headers := http.Header{"Authorization": {"Bearer " + token.AccessToken}, "Accept": {"application/json"}}
	if token.AccountID != "" {
		headers.Set("ChatGPT-Account-Id", token.AccountID)
	}
	var operation struct {
		ID string `json:"operation_id"`
	}
	if err := g.call("host.http.operation_open", map[string]string{"host_callback_id": callbackID}, &operation); err != nil {
		return quota{}, errors.New("Could not open quota query transport.")
	}
	// Bound quota probes without setting deadlines on model execution or generation.
	cancelDone := make(chan struct{})
	timer := time.AfterFunc(8*time.Second, func() {
		defer close(cancelDone)
		_ = g.call("host.http.cancel", map[string]string{"host_callback_id": callbackID, "operation_id": operation.ID}, nil)
	})
	defer func() {
		if !timer.Stop() {
			<-cancelDone
		}
	}()
	var response struct {
		StatusCode int
		Body       []byte
	}
	err := g.call("host.http.do", map[string]any{
		"host_callback_id": callbackID, "operation_id": operation.ID,
		"method": "GET", "url": usageURL, "headers": headers,
	}, &response)
	if err != nil {
		return quota{}, errors.New("Quota query failed or timed out.")
	}
	if response.StatusCode != http.StatusOK {
		return quota{}, fmt.Errorf("Quota endpoint returned HTTP %d.", response.StatusCode)
	}
	return parseQuota(response.Body)
}

func parseQuota(raw []byte) (quota, error) {
	type upstreamWindow struct {
		Used    *float64 `json:"used_percent"`
		Seconds int64    `json:"limit_window_seconds"`
		ResetAt int64    `json:"reset_at"`
	}
	var response struct {
		RateLimit struct {
			Primary   *upstreamWindow `json:"primary_window"`
			Secondary *upstreamWindow `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return quota{}, errors.New("Quota endpoint returned invalid JSON.")
	}
	var q quota
	for _, w := range []*upstreamWindow{response.RateLimit.Primary, response.RateLimit.Secondary} {
		if w == nil {
			continue
		}
		if w.Used == nil || *w.Used < 0 || *w.Used > 100 || w.ResetAt <= 0 {
			return quota{}, errors.New("Quota window has invalid usage or reset data.")
		}
		value := &window{Used: *w.Used, ResetAt: w.ResetAt}
		switch w.Seconds {
		case 18000:
			q.FiveHour = value
		case 604800:
			q.Weekly = value
		default:
			return quota{}, errors.New("Quota endpoint returned an unsupported window duration.")
		}
	}
	if q.FiveHour == nil && q.Weekly == nil {
		return quota{}, errors.New("Quota endpoint returned no recognized quota windows.")
	}
	return q, nil
}

func (g *guard) status(req managementRequest) managementResponse {
	cfg := g.settings()
	var refreshError string
	if req.Query.Get("refresh") == "1" {
		var list struct {
			Files []authEntry `json:"files"`
		}
		if err := g.call("host.auth.list", struct{}{}, &list); err != nil {
			refreshError = "Could not list credentials."
		} else {
			for _, entry := range list.Files {
				if !entry.isCodex() || entry.Disabled || entry.Index == "" {
					continue
				}
				a := g.account(entry.Index)
				a.mu.Lock()
				g.refreshLocked(a, entry.Index, req.HostCallbackID, cfg, true)
				a.mu.Unlock()
			}
		}
	}
	g.mu.Lock()
	accounts := make(map[string]*account, len(g.accounts))
	for id, a := range g.accounts {
		accounts[id] = a
	}
	g.mu.Unlock()
	statuses := make([]accountStatus, 0, len(accounts))
	for index, a := range accounts {
		a.mu.Lock()
		if !a.notCodex {
			reason, _ := quotaBlock(a.quota, cfg, g.now())
			statuses = append(statuses, accountStatus{
				Index: index, CheckedAt: a.checked, Quota: a.quota,
				Blocked: reason != "" || a.err != "", Reason: reason, LastError: a.err,
				NeedsProbe: needsProbe(a, g.now(), cfg),
			})
		}
		a.mu.Unlock()
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Index < statuses[j].Index })
	body, _ := json.Marshal(map[string]any{"plugin": pluginID, "version": version, "config": cfg, "accounts": statuses, "refresh_error": refreshError})
	return managementResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}}, Body: body}
}
