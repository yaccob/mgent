package runner

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"mgent/internal/proto"
)

// Which models a CLI offers depends on its version and on the account it is
// signed in with, so each CLI is asked itself. That takes seconds, so it
// happens in the background and the result is kept until either changes.

type modelList struct {
	key    string // what the list depends on
	at     time.Time
	models []proto.ModelInfo
	err    bool
}

const (
	modelsMaxAge  = 12 * time.Hour
	modelsRetryIn = 30 * time.Minute
)

// knownModels returns the models listed for the CLI in its current state, and
// starts listing them if that is due.
func (r *Runner) knownModels(in proto.BackendInfo) []proto.ModelInfo {
	key := strings.Join([]string{in.Path, in.Version, in.Auth, in.AuthText, in.Account, boolStr(r.backendConfig(in.ID).Existing)}, "\x00")
	r.tools.mu.Lock()
	defer r.tools.mu.Unlock()
	l, ok := r.tools.models[in.ID]
	due := !ok || l.key != key || time.Since(l.at) > modelsMaxAge || (l.err && time.Since(l.at) > modelsRetryIn)
	if due && !r.tools.listing[in.ID] && in.Auth != proto.AuthNone {
		r.tools.listing[in.ID] = true
		go r.updateModels(in, key)
	}
	if !ok || l.key != key && len(l.models) == 0 {
		return nil
	}
	return l.models // (an old list is better than none while a new one is made)
}

func boolStr(b bool) string {
	if b {
		return "1"
	}
	return ""
}

func (r *Runner) updateModels(in proto.BackendInfo, key string) {
	models, err := r.listModels(in.ID, in.Path)
	if err != nil {
		log.Printf("could not list the models of %s: %v", in.ID, err)
	}
	r.tools.mu.Lock()
	delete(r.tools.listing, in.ID)
	old := r.tools.models[in.ID]
	if err != nil {
		models = old.models
	}
	r.tools.models[in.ID] = modelList{key: key, at: time.Now(), models: models, err: err != nil}
	r.tools.mu.Unlock()
	r.refreshTools(true)
}

// listModels asks the CLI. Nothing is sent to a model.
func (r *Runner) listModels(id, path string) ([]proto.ModelInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var args []string
	switch id {
	case "claude":
		args = []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose"}
	case "codex":
		args = []string{"app-server"}
	default:
		args = backends[id].(acpBackend).args(r, "")
	}
	cmd := r.toolCommand(ctx, id, path, args...)
	cmd.Dir = filepath.Join(r.cfg.WorkDir, "agents", "empty") // nothing to look at, nothing to trust
	os.MkdirAll(cmd.Dir, 0o700)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		stdin.Close()
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
	}()
	if id == "claude" {
		return claudeModels(stdin, stdout)
	}
	rpc := newRPC(stdin)
	go rpc.read(stdout)
	if id == "codex" {
		return codexModels(rpc)
	}
	return acpModels(rpc, cmd.Dir)
}

// claudeModels: the answer to the initialize request of its control protocol.
func claudeModels(w io.Writer, out io.Reader) ([]proto.ModelInfo, error) {
	if _, err := io.WriteString(w, `{"type":"control_request","request_id":"models","request":{"subtype":"initialize"}}`+"\n"); err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(out, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		var m struct {
			Type     string `json:"type"`
			Response struct {
				Subtype  string `json:"subtype"`
				Error    string `json:"error"`
				Response struct {
					Models []struct {
						Value       string `json:"value"`
						Resolved    string `json:"resolvedModel"`
						Name        string `json:"displayName"`
						Description string `json:"description"`
					} `json:"models"`
				} `json:"response"`
			} `json:"response"`
		}
		if json.Unmarshal(line, &m) == nil && m.Type == "control_response" {
			if m.Response.Subtype != "success" {
				return nil, errors.New("claude: " + m.Response.Error)
			}
			var list []proto.ModelInfo
			def := ""
			for _, x := range m.Response.Response.Models {
				if x.Value == "default" {
					def = x.Resolved
					continue
				}
				list = append(list, proto.ModelInfo{ID: x.Value, Name: x.Name, Description: x.Description})
			}
			for _, x := range m.Response.Response.Models {
				for i := range list {
					if def != "" && list[i].ID == x.Value && x.Resolved == def {
						list[i].Default, def = true, ""
					}
				}
			}
			return list, nil
		}
		if err != nil {
			return nil, errors.New("claude ended without listing its models")
		}
	}
}

func codexModels(rpc *rpcConn) ([]proto.ModelInfo, error) {
	if err := rpc.call("initialize", map[string]any{"clientInfo": map[string]any{"name": "agent-runner", "title": "Agent runner", "version": "1"}}, nil); err != nil {
		return nil, err
	}
	rpc.write(map[string]any{"method": "initialized"})
	var list []proto.ModelInfo
	cursor := ""
	for range 20 {
		var page struct {
			Data []struct {
				ID          string `json:"id"`
				Model       string `json:"model"`
				Name        string `json:"displayName"`
				Description string `json:"description"`
				Hidden      bool   `json:"hidden"`
				Default     bool   `json:"isDefault"`
			} `json:"data"`
			Next *string `json:"nextCursor"`
		}
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := rpc.call("model/list", params, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			if !m.Hidden {
				list = append(list, proto.ModelInfo{ID: cmp.Or(m.Model, m.ID), Name: m.Name, Description: m.Description, Default: m.Default})
			}
		}
		if page.Next == nil || *page.Next == "" {
			break
		}
		cursor = *page.Next
	}
	return list, nil
}

// acpModels: an (unused) session tells which models it could use.
func acpModels(rpc *rpcConn, dir string) ([]proto.ModelInfo, error) {
	var caps struct {
		Agent struct {
			Session struct {
				Close *struct{} `json:"close"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	if err := rpc.call("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, &caps); err != nil {
		return nil, err
	}
	var sess struct {
		ID     string `json:"sessionId"`
		Models struct {
			Available []struct {
				ID          string `json:"modelId"`
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"availableModels"`
			Current string `json:"currentModelId"`
		} `json:"models"`
	}
	if err := rpc.call("session/new", map[string]any{"cwd": dir, "mcpServers": []any{}}, &sess); err != nil {
		return nil, err
	}
	if caps.Agent.Session.Close != nil {
		rpc.call("session/close", map[string]any{"sessionId": sess.ID}, nil)
	}
	var list []proto.ModelInfo
	for _, m := range sess.Models.Available {
		d := m.Description
		if d == m.ID || d == m.Name {
			d = ""
		}
		list = append(list, proto.ModelInfo{ID: m.ID, Name: m.Name, Description: d, Default: m.ID == sess.Models.Current})
	}
	if len(list) == 0 {
		return nil, errors.New("it did not say")
	}
	return list, nil
}
