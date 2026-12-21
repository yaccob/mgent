package runner

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"os"
	"strings"
	"time"

	"mgent/internal/proto"
)

// Antigravity CLI reports quota windows via `agy usage --json` (zero tokens
// consumed). The runner caches snapshots in the background (refreshed in
// toolLoop every few minutes) and also refreshes immediately after an AGY turn.

type usageCache struct {
	key     string
	at      time.Time
	windows map[string]proto.UsageWindowInfo
	err     bool
}

const (
	usageMaxAge  = 5 * time.Minute
	usageRetryIn = 5 * time.Minute
)

func (r *Runner) knownUsage(in proto.BackendInfo) map[string]proto.UsageWindowInfo {
	key := strings.Join([]string{in.Path, in.Version, in.Auth, in.AuthText, in.Account, boolStr(r.backendConfig(in.ID).Existing)}, "\x00")
	r.tools.mu.Lock()
	defer r.tools.mu.Unlock()
	c, ok := r.tools.usage[in.ID]
	due := !ok || c.key != key || time.Since(c.at) > usageMaxAge || (c.err && time.Since(c.at) > usageRetryIn)
	if due && !r.tools.fetchingUsage[in.ID] && in.Auth == proto.AuthOK {
		r.tools.fetchingUsage[in.ID] = true
		go r.updateUsage(in, key)
	}
	if !ok || (c.key != key && len(c.windows) == 0) {
		return nil
	}
	return c.windows
}

func (r *Runner) updateUsage(in proto.BackendInfo, key string) {
	windows, err := r.fetchAgyUsage(in.Path)
	if err != nil {
		log.Printf("could not read usage of %s: %v", in.ID, err)
	}
	r.tools.mu.Lock()
	delete(r.tools.fetchingUsage, in.ID)
	old := r.tools.usage[in.ID]
	if err != nil {
		windows = old.windows
	}
	r.tools.usage[in.ID] = usageCache{key: key, at: time.Now(), windows: windows, err: err != nil}
	r.tools.mu.Unlock()
	if err == nil && len(windows) > 0 {
		r.refreshTools(true)
	}
}

func (r *Runner) fetchAgyUsage(path string) (map[string]proto.UsageWindowInfo, error) {
	if path == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := r.toolCommand(ctx, "agy", path, "usage", "--json")
	cmd.Env = r.agyCLIEnv(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseAgyUsage(out), nil
}

// refreshAgyUsage fetches fresh quota windows right after an AGY turn and emits
// a normalized rate_limit_event so the server updates /accounts immediately.
func (r *Runner) refreshAgyUsage(s *session) {
	in := r.toolInfo("agy")
	if in.Path == "" {
		return
	}
	windows, err := r.fetchAgyUsage(in.Path)
	if err != nil || len(windows) == 0 {
		return
	}
	key := strings.Join([]string{in.Path, in.Version, in.Auth, in.AuthText, in.Account, boolStr(r.backendConfig("agy").Existing)}, "\x00")
	r.tools.mu.Lock()
	r.tools.usage["agy"] = usageCache{key: key, at: time.Now(), windows: windows}
	r.tools.mu.Unlock()

	unified := map[string]any{}
	for id, w := range windows {
		entry := map[string]any{"utilization": w.Used}
		if w.ResetsAt > 0 {
			entry["resetsAt"] = w.ResetsAt
		}
		unified[id] = entry
	}
	s.emit("rate_limit_event", map[string]any{
		"type":            "rate_limit_event",
		"session_id":      s.sessionID,
		"rate_limit_info": map[string]any{"status": "allowed", "unifiedWindows": unified},
	})
}

// parseAgyUsage extracts the quota buckets from `agy usage --json`.
func parseAgyUsage(raw []byte) map[string]proto.UsageWindowInfo {
	var resp struct {
		Command struct {
			Data struct {
				Groups []struct {
					Buckets []struct {
						ID                string   `json:"id"`
						RemainingFraction *float64 `json:"remaining_fraction"`
						ResetTime         string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if json.Unmarshal(raw, &resp) != nil {
		return nil
	}
	out := map[string]proto.UsageWindowInfo{}
	for _, g := range resp.Command.Data.Groups {
		for _, b := range g.Buckets {
			if b.ID == "" || b.RemainingFraction == nil {
				continue
			}
			used := math.Max(0, math.Min(1, 1-*b.RemainingFraction))
			var resetsAt int64
			if b.ResetTime != "" {
				if t, err := time.Parse(time.RFC3339, b.ResetTime); err == nil {
					resetsAt = t.UnixMilli()
				}
			}
			out[b.ID] = proto.UsageWindowInfo{Used: used, ResetsAt: resetsAt}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
