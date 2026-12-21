package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"mgent/internal/proto"
)

// Signing in to the other agent CLIs. As with Claude, the runner only relays
// what a human would see and type in a terminal.

func (r *Runner) runLogin(l *claudeLogin) proto.LoginUpdate {
	if l.backend == "claude" {
		return r.runClaudeLogin(l)
	}
	fail := func(msg string) proto.LoginUpdate {
		return proto.LoginUpdate{Status: proto.LoginFailed, Error: msg}
	}
	t, ok := tools[l.backend]
	if !ok {
		return fail("This runner does not know " + l.backend + ".")
	}
	path := r.toolInfo(l.backend).Path
	if path == "" {
		return fail(t.label + " is not installed on this machine (yet).")
	}
	if r.backendConfig(l.backend).Existing {
		return fail("This machine is set to use its own " + t.label + " login. Turn that off to sign in from here.")
	}
	os.MkdirAll(r.toolHome(l.backend), 0o700)
	var u proto.LoginUpdate
	switch l.backend {
	case "codex":
		u = r.deviceLogin(l, r.toolCommand(context.Background(), l.backend, path, "login", "--device-auth"))
	case "copilot":
		os.Remove(filepath.Join(r.toolHome(l.backend), signedInNote))
		u = r.deviceLogin(l, r.toolCommand(context.Background(), l.backend, path, "login", "--device-code"))
		if u.Status == proto.LoginDone {
			os.WriteFile(filepath.Join(r.toolHome(l.backend), signedInNote), nil, 0o600)
		}
	case "gemini":
		u = r.geminiLogin(l, path)
	case "agy":
		u = r.agyLogin(l, path)
	}
	return u
}

var (
	deviceURLRe  = regexp.MustCompile(`https://[^\s"'<>]+`)
	deviceCodeRe = regexp.MustCompile(`\b[A-Z0-9]{4}-[A-Z0-9]{4,6}\b`)
)

// deviceLogin: the CLI shows an address and a code to enter there, and ends
// once the human has done that.
func (r *Runner) deviceLogin(l *claudeLogin, cmd *exec.Cmd) proto.LoginUpdate {
	cmd.Env = append(cmd.Env, "BROWSER=true", "NO_COLOR=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe() // stays open: some CLIs give up at its end
	if err != nil {
		return proto.LoginUpdate{Status: proto.LoginFailed, Error: err.Error()}
	}
	defer stdin.Close()
	out, stop := make(chan string, 64), make(chan struct{})
	defer close(stop)
	lw := &lineWriter{fn: func(s string) { send(out, strings.TrimSpace(ansiRe.ReplaceAllString(s, "")), stop) }}
	cmd.Stdout, cmd.Stderr = lw, lw
	if err := cmd.Start(); err != nil {
		return proto.LoginUpdate{Status: proto.LoginFailed, Error: "could not start " + l.backend + ": " + err.Error()}
	}
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		lw.flush()
		exited <- err
	}()
	url, code, last := "", "", ""
	line := func(s string) {
		if s == "" {
			return
		}
		last = s
		if url != "" && code != "" {
			return
		}
		if url == "" {
			url = strings.TrimRight(deviceURLRe.FindString(s), ".,)")
		}
		if code == "" {
			code = deviceCodeRe.FindString(deviceURLRe.ReplaceAllString(s, ""))
		}
		if url != "" && code != "" {
			r.reportLogin(l.ctx, proto.LoginUpdate{ID: l.id, Status: proto.LoginWaiting, URL: url, UserCode: code})
		}
	}
	for {
		select {
		case <-l.ctx.Done():
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exited
			if errors.Is(l.ctx.Err(), context.DeadlineExceeded) {
				return proto.LoginUpdate{Status: proto.LoginFailed, Error: "The sign-in was not completed in time."}
			}
			return proto.LoginUpdate{Status: proto.LoginCancelled}
		case s := <-out:
			line(s)
		case <-l.codes: // nothing to paste in this flow
		case err := <-exited:
			for len(out) > 0 {
				line(<-out)
			}
			if err != nil || url == "" {
				if last == "" {
					last = "the sign-in ended unexpectedly"
				}
				return proto.LoginUpdate{Status: proto.LoginFailed, Error: last}
			}
			return proto.LoginUpdate{Status: proto.LoginDone}
		}
	}
}

// geminiLogin: Gemini CLI signs in through its agent protocol only: it prints
// the address between the messages and reads the code from the same stdin.
func (r *Runner) geminiLogin(l *claudeLogin, path string) proto.LoginUpdate {
	fail := func(msg string) proto.LoginUpdate {
		return proto.LoginUpdate{Status: proto.LoginFailed, Error: msg}
	}
	cmd := r.toolCommand(context.Background(), "gemini", path, "--acp")
	cmd.Env = append(cmd.Env, "NO_COLOR=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fail(err.Error())
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fail(err.Error())
	}
	out, stop := make(chan string, 256), make(chan struct{})
	lw := &lineWriter{fn: func(s string) { send(out, s, stop) }}
	cmd.Stderr = lw
	if err := cmd.Start(); err != nil {
		return fail("could not start gemini: " + err.Error())
	}
	rpc := newRPC(stdin)
	rpc.raw = func(s string) { send(out, s, stop) }
	go rpc.read(stdout)
	defer func() {
		close(stop)
		stdin.Close()
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
	}()
	initialized := rpc.start("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	var authed <-chan rpcMsg
	url, problem := "", ""
	var verifyC <-chan time.Time
	for {
		select {
		case <-l.ctx.Done():
			if errors.Is(l.ctx.Err(), context.DeadlineExceeded) {
				return fail("No code was entered in time.")
			}
			return proto.LoginUpdate{Status: proto.LoginCancelled}
		case m := <-initialized:
			if err := finishCall(m, nil); err != nil {
				return fail(err.Error())
			}
			initialized = nil
			authed = rpc.start("authenticate", map[string]any{"methodId": "oauth-personal"})
		case m := <-authed:
			if err := finishCall(m, nil); err != nil {
				if problem != "" {
					return fail(problem)
				}
				return fail(err.Error())
			}
			return proto.LoginUpdate{Status: proto.LoginDone}
		case s := <-out:
			s = strings.TrimSpace(ansiRe.ReplaceAllString(s, ""))
			if i := strings.Index(s, "Failed to authenticate"); i >= 0 {
				if problem == "" {
					problem = s[i:]
				}
			}
			// A rejected code is followed by a new address.
			if u := deviceURLRe.FindString(s); strings.HasPrefix(u, "https://accounts.google.com/") && u != url {
				url, verifyC = u, nil
				r.reportLogin(l.ctx, proto.LoginUpdate{ID: l.id, Status: proto.LoginWaiting, URL: url, Error: problem})
				problem = ""
			}
		case code := <-l.codes:
			if url == "" || verifyC != nil {
				continue
			}
			problem = ""
			verifyC = time.After(loginVerifyTimeout)
			rpc.mu.Lock()
			stdin.Write([]byte(strings.Join(strings.Fields(code), "") + "\n"))
			rpc.mu.Unlock()
		case <-verifyC:
			return fail("Gemini CLI did not finish the sign-in. Check this machine's internet connection and try again.")
		}
	}
}

// agyLogin drives `agy login --no-browser`: it prints a Google OAuth URL and
// reads the authorization code (or full callback URL) from stdin.
func (r *Runner) agyLogin(l *claudeLogin, path string) proto.LoginUpdate {
	fail := func(msg string) proto.LoginUpdate {
		return proto.LoginUpdate{Status: proto.LoginFailed, Error: msg}
	}
	cmd := r.toolCommand(context.Background(), "agy", path, "login", "--no-browser")
	cmd.Env = append(r.agyCLIEnv(os.Environ()), "BROWSER=true", "NO_COLOR=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fail(err.Error())
	}
	out, errLines := make(chan string, 64), make(chan string, 64)
	stop := make(chan struct{})
	defer close(stop)
	outW := &lineWriter{fn: func(s string) { send(out, s, stop) }}
	lw := &lineWriter{fn: func(s string) { send(errLines, s, stop) }}
	cmd.Stdout = outW
	cmd.Stderr = lw
	if err := cmd.Start(); err != nil {
		return fail("could not start agy: " + err.Error())
	}
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		outW.flush()
		lw.flush()
		exited <- err
	}()
	kill := func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-exited
	}

	var url, lastErr string
	var verifyC <-chan time.Time
	onLine := func(s string, isErr bool) {
		s = strings.TrimSpace(ansiRe.ReplaceAllString(s, ""))
		if s == "" {
			return
		}
		if isErr {
			lastErr = strings.TrimPrefix(s, "Error: ")
		}
		if url == "" {
			if u := deviceURLRe.FindString(s); strings.HasPrefix(u, "https://accounts.google.com/") {
				url = strings.TrimRight(u, ".,)")
				r.reportLogin(l.ctx, proto.LoginUpdate{ID: l.id, Status: proto.LoginWaiting, URL: url})
			}
		}
	}
	for {
		select {
		case <-l.ctx.Done():
			kill()
			if errors.Is(l.ctx.Err(), context.DeadlineExceeded) {
				return fail("No code was entered in time.")
			}
			return proto.LoginUpdate{Status: proto.LoginCancelled}
		case s := <-out:
			onLine(s, false)
		case s := <-errLines:
			onLine(s, true)
		case code := <-l.codes:
			if url == "" || verifyC != nil {
				continue
			}
			lastErr = ""
			verifyC = time.After(loginVerifyTimeout)
			// Keep the full string (agy accepts either the bare code or the full callback URL).
			if _, err := io.WriteString(stdin, strings.TrimSpace(code)+"\n"); err != nil {
				continue
			}
		case <-verifyC:
			kill()
			return fail("Antigravity CLI did not finish the sign-in. Check this machine's internet connection and try again.")
		case err := <-exited:
			for len(out) > 0 {
				onLine(<-out, false)
			}
			for len(errLines) > 0 {
				onLine(<-errLines, true)
			}
			if l.ctx.Err() != nil && err != nil {
				return proto.LoginUpdate{Status: proto.LoginCancelled}
			}
			if err != nil || url == "" {
				if lastErr == "" {
					lastErr = "`agy login --no-browser` ended without signing in"
					if err != nil {
						lastErr += " (" + err.Error() + ")"
					}
				}
				return fail(lastErr)
			}
			return proto.LoginUpdate{Status: proto.LoginDone}
		}
	}
}
