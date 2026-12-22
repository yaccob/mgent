package server

import (
	"context"
	"crypto/tls"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mgent/internal/proto"

	"golang.org/x/crypto/acme/autocert"
)

//go:embed web
var webFS embed.FS

type Server struct {
	DataDir     string
	Addr        string
	DownloadDir string // directory holding prebuilt runner binaries

	// HTTPS (optional). Domains → automatic Let's Encrypt certificates;
	// CertFile/KeyFile → your own certificate. TLSAddr is the HTTPS listener.
	Domains   []string
	ACMEEmail string
	CertFile  string
	KeyFile   string
	TLSAddr   string
	// DNS-01 validation (any port works): provider "ionos" + its API key.
	DNSProvider   string
	DNSAPIKey     string
	ACMEDirectory string // default: Let's Encrypt production
	DynDNS        bool   // keep the domains' A records at our public IP

	KeepRunEvents time.Duration // the events of runs that ended longer ago are deleted (0 = never)

	db  *sql.DB
	hub *hub

	mu     sync.Mutex
	queues map[string][]proto.Command
	polls  map[string]int // poll generation per machine; only the newest poll may take commands
	notify map[string]chan struct{}
	workCh chan struct{} // closed & replaced whenever new work may be claimable

	gitc *gitCache

	ghWake chan struct{} // local changes may have to go to GitHub

	loginMu sync.Mutex
	logins  map[string]*nodeLogin // node id → latest sign-in (in memory only)

	claimMu sync.Mutex // one claimWork at a time, for limits that span machines
	limitMu sync.Mutex // agents' usage limits (read-modify-write of nodes.backend_limits)
	usageMu sync.Mutex // the same for nodes.backend_usage

	internalToken string // lets the server talk to its own git endpoint
}

func New(dataDir, addr, downloadDir string) (*Server, error) {
	// Must be absolute: git http-backend runs as CGI with its working directory
	// set to git's own directory, so a relative GIT_PROJECT_ROOT would not resolve.
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	if downloadDir != "" {
		if downloadDir, err = filepath.Abs(downloadDir); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "repos"), 0o755); err != nil {
		return nil, err
	}
	if err := renameOldDB(dataDir); err != nil {
		return nil, err
	}
	db, err := openDB(filepath.Join(dataDir, "mgent.db"))
	if err != nil {
		return nil, err
	}
	s := &Server{
		DataDir: dataDir, Addr: addr, DownloadDir: downloadDir, db: db,
		hub:    newHub(),
		gitc:   newGitCache(),
		ghWake: make(chan struct{}, 1),
		logins: map[string]*nodeLogin{},
		queues: map[string][]proto.Command{},
		polls:  map[string]int{},
		notify: map[string]chan struct{}{},
		workCh: make(chan struct{}),

		internalToken: randToken("mci_"),
	}
	s.ensurePrimaryRepos()
	// Re-apply repo config for existing repos (e.g. after upgrades).
	rows, err := db.Query(`SELECT CASE WHEN r.is_primary=1 THEN p.slug ELSE p.slug || '/' || r.name END FROM repos r JOIN projects p ON p.id=r.project_id`)
	if err == nil {
		var keys []string
		for rows.Next() {
			var k string
			rows.Scan(&k)
			keys = append(keys, k)
		}
		rows.Close()
		for _, k := range keys {
			configureRepo(s.repoPath(k))
			s.gitc.dirty[k] = time.Now() // may never have been compacted
		}
	}
	return s, nil
}

func (s *Server) logf(f string, a ...any) { log.Printf(f, a...) }

func (s *Server) listenPort() string {
	_, port, err := net.SplitHostPort(s.Addr)
	if err != nil {
		return ":8090"
	}
	return ":" + port
}

func fileModTime(f *os.File) time.Time {
	if st, err := f.Stat(); err == nil {
		return st.ModTime()
	}
	return time.Time{}
}

func (s *Server) Run() error {
	s.migrateAccess()
	s.ensureAdmin()
	s.joinToken()
	go s.reaper()
	go s.mirrorLoop()
	go s.ghLoop()
	go s.maintenanceLoop()
	go s.updateCheckLoop()
	go s.runEventsLoop()
	mux := http.NewServeMux()
	s.routes(mux)
	handler := logMiddleware(s.authMiddleware(mux))
	newSrv := func(addr string, h http.Handler) *http.Server {
		return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 5 * time.Minute}
	}
	errc := make(chan error, 2)
	httpHandler := handler
	if s.DynDNS {
		if s.DNSProvider != "ionos" || len(s.Domains) == 0 {
			return errors.New("dynamic DNS needs MC_DOMAIN and MC_DNS_PROVIDER=ionos")
		}
		go runDynDNS(context.Background(), newIONOS(s.DNSAPIKey), s.Domains)
	}
	switch {
	case len(s.Domains) > 0 && s.DNSProvider != "":
		var p dnsProvider
		switch s.DNSProvider {
		case "ionos":
			if s.DNSAPIKey == "" {
				return errors.New("MC_DNS_API_KEY is required for MC_DNS_PROVIDER=ionos")
			}
			p = newIONOS(s.DNSAPIKey)
		case "cloudflare":
			if s.DNSAPIKey == "" {
				return errors.New("MC_DNS_API_KEY (a Cloudflare API token) is required for MC_DNS_PROVIDER=cloudflare")
			}
			p = newCloudflare(s.DNSAPIKey)
		default:
			return fmt.Errorf("unknown DNS provider %q (supported: cloudflare, ionos)", s.DNSProvider)
		}
		m := newDNSCertManager(s.Domains, s.ACMEEmail, filepath.Join(s.DataDir, "certs"), s.ACMEDirectory, p)
		m.Start(context.Background())
		tsrv := newSrv(s.TLSAddr, handler)
		tsrv.TLSConfig = &tls.Config{GetCertificate: m.GetCertificate, MinVersion: tls.VersionTLS12}
		go func() { errc <- tsrv.ListenAndServeTLS("", "") }()
		log.Printf("HTTPS on %s for %s (Let's Encrypt via %s DNS)", s.TLSAddr, strings.Join(s.Domains, ", "), s.DNSProvider)
	case len(s.Domains) > 0:
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(s.Domains...),
			Cache:      autocert.DirCache(filepath.Join(s.DataDir, "certs")),
			Email:      s.ACMEEmail,
		}
		tsrv := newSrv(s.TLSAddr, handler)
		tsrv.TLSConfig = m.TLSConfig() // includes the TLS-ALPN-01 challenge: only the HTTPS port must be reachable
		go func() { errc <- tsrv.ListenAndServeTLS("", "") }()
		httpHandler = m.HTTPHandler(handler) // also answers HTTP-01 challenges; other requests are served normally
		log.Printf("HTTPS on %s with Let's Encrypt certificates for %s (TLS-ALPN challenge: external port 443 must reach this port)", s.TLSAddr, strings.Join(s.Domains, ", "))
	case s.CertFile != "":
		tsrv := newSrv(s.TLSAddr, handler)
		go func() { errc <- tsrv.ListenAndServeTLS(s.CertFile, s.KeyFile) }()
		log.Printf("HTTPS on %s with certificate %s", s.TLSAddr, s.CertFile)
	}
	if s.Addr != "" && s.Addr != "off" {
		go func() { errc <- newSrv(s.Addr, httpHandler).ListenAndServe() }()
		log.Printf("HTTP on %s", s.Addr)
	}
	log.Printf("mgent server %s (data: %s)", proto.Version, s.DataDir)
	return <-errc
}

func logMiddleware(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if os.Getenv("MC_DEBUG") != "" {
			log.Printf("%s %s", r.Method, r.URL.Path)
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) routes(m *http.ServeMux) {
	m.HandleFunc("/git/", s.handleGit)

	// Auth
	m.HandleFunc("GET /api/auth", s.apiAuth)
	m.HandleFunc("/api/login", s.apiLogin)
	m.HandleFunc("POST /api/logout", s.apiLogout)
	m.HandleFunc("GET /api/users", s.apiUsers)
	m.HandleFunc("POST /api/users", s.apiCreateUser)
	m.HandleFunc("PATCH /api/users/{id}", s.apiUpdateUser)
	m.HandleFunc("DELETE /api/users/{id}", s.apiDeleteUser)
	m.HandleFunc("GET /api/runner-setup", s.apiRunnerSetup)
	m.HandleFunc("GET /api/tokens", s.apiTokens)
	m.HandleFunc("POST /api/tokens", s.apiCreateToken)
	m.HandleFunc("DELETE /api/tokens/{id}", s.apiDeleteToken)
	m.HandleFunc("/mcp", s.handleMCP)
	m.HandleFunc("POST /api/runner-setup/rotate", s.apiRunnerSetup)

	// UI API
	m.HandleFunc("GET /api/events", s.handleEvents)
	m.HandleFunc("GET /api/overview", s.apiOverview)
	m.HandleFunc("GET /api/projects", s.apiProjects)
	m.HandleFunc("POST /api/projects", s.apiCreateProject)
	m.HandleFunc("GET /api/projects/{slug}", s.apiProject)
	m.HandleFunc("PATCH /api/projects/{slug}", s.apiUpdateProject)
	m.HandleFunc("DELETE /api/projects/{slug}", s.apiDeleteProject)
	m.HandleFunc("GET /api/projects/{slug}/issues", s.apiIssues)
	m.HandleFunc("GET /api/projects/{slug}/board", s.apiBoard)
	m.HandleFunc("POST /api/projects/{slug}/issues", s.apiCreateIssue)
	m.HandleFunc("GET /api/projects/{slug}/issues/{n}", s.apiIssue)
	m.HandleFunc("PATCH /api/projects/{slug}/issues/{n}", s.apiUpdateIssue)
	m.HandleFunc("DELETE /api/projects/{slug}/issues/{n}", s.apiDeleteIssue)
	m.HandleFunc("POST /api/projects/{slug}/issues/{n}/comments", s.apiComment)
	m.HandleFunc("POST /api/projects/{slug}/issues/{n}/merge", s.apiMerge)
	m.HandleFunc("POST /api/projects/{slug}/issues/{n}/request-changes", s.apiRequestChanges)
	m.HandleFunc("GET /api/projects/{slug}/messages", s.apiMessages)
	m.HandleFunc("POST /api/projects/{slug}/messages", s.apiPostMessage)
	m.HandleFunc("GET /api/projects/{slug}/assistant", s.apiAssistant)
	m.HandleFunc("DELETE /api/projects/{slug}/assistant", s.apiResetAssistant)
	m.HandleFunc("GET /api/projects/{slug}/runs", s.apiProjectRuns)
	m.HandleFunc("GET /api/projects/{slug}/repos", s.apiRepos)
	m.HandleFunc("POST /api/projects/{slug}/repos", s.apiCreateRepo)
	m.HandleFunc("PATCH /api/projects/{slug}/repos/{repo}", s.apiUpdateRepo)
	m.HandleFunc("DELETE /api/projects/{slug}/repos/{repo}", s.apiDeleteRepo)
	m.HandleFunc("POST /api/projects/{slug}/repos/{repo}/mirrors", s.apiCreateMirror)
	m.HandleFunc("PATCH /api/projects/{slug}/repos/{repo}/mirrors/{mid}", s.apiUpdateMirror)
	m.HandleFunc("DELETE /api/projects/{slug}/repos/{repo}/mirrors/{mid}", s.apiDeleteMirror)
	m.HandleFunc("POST /api/projects/{slug}/repos/{repo}/mirrors/{mid}/sync", s.apiSyncMirror)
	m.HandleFunc("GET /api/projects/{slug}/github", s.apiGitHubIssues)
	m.HandleFunc("POST /api/projects/{slug}/github/import", s.apiGitHubImport)
	m.HandleFunc("POST /api/projects/{slug}/issues/{n}/github/decide", s.apiGitHubDecide)
	m.HandleFunc("POST /api/projects/{slug}/issues/{n}/github/sync", s.apiGitHubSync)
	m.HandleFunc("DELETE /api/projects/{slug}/issues/{n}/github", s.apiGitHubUnlink)
	m.HandleFunc("GET /api/settings/github", s.apiGitHubSettings)
	m.HandleFunc("PUT /api/settings/github", s.apiGitHubSettings)
	m.HandleFunc("GET /api/settings/runners", s.apiRunnerSettings)
	m.HandleFunc("PUT /api/settings/runners", s.apiRunnerSettings)
	m.HandleFunc("GET /api/projects/{slug}/repo/branches", s.apiBranches)
	m.HandleFunc("GET /api/projects/{slug}/repo/tree", s.apiTree)
	m.HandleFunc("GET /api/projects/{slug}/repo/blob", s.apiBlob)
	m.HandleFunc("GET /api/projects/{slug}/repo/log", s.apiLog)
	m.HandleFunc("GET /api/projects/{slug}/repo/commit", s.apiCommit)
	m.HandleFunc("POST /api/projects/{slug}/stop", s.apiStopProject)
	m.HandleFunc("POST /api/projects/{slug}/resume", s.apiResumeProject)
	m.HandleFunc("GET /api/projects/{slug}/artifacts", s.apiArtifacts)
	m.HandleFunc("PUT /api/projects/{slug}/artifacts/{name...}", s.apiPutArtifact)
	m.HandleFunc("GET /api/projects/{slug}/artifacts/{name...}", s.apiGetArtifact)
	m.HandleFunc("HEAD /api/projects/{slug}/artifacts/{name...}", s.apiGetArtifact)
	m.HandleFunc("DELETE /api/projects/{slug}/artifacts/{name...}", s.apiDeleteArtifact)
	m.HandleFunc("GET /api/questions", s.apiQuestions)
	m.HandleFunc("POST /api/questions/{id}/answer", s.apiAnswerQuestion)
	m.HandleFunc("GET /api/nodes", s.apiNodes)
	m.HandleFunc("PATCH /api/nodes/{id}", s.apiUpdateNode)
	m.HandleFunc("DELETE /api/nodes/{id}", s.apiDeleteNode)
	m.HandleFunc("PUT /api/nodes/{id}/projects/{slug}", s.apiAssignNode)
	m.HandleFunc("DELETE /api/nodes/{id}/projects/{slug}", s.apiUnassignNode)
	m.HandleFunc("GET /api/nodes/{id}/login/{backend}", s.apiNodeLogin)
	m.HandleFunc("POST /api/nodes/{id}/login/{backend}", s.apiStartLogin)
	m.HandleFunc("DELETE /api/nodes/{id}/login/{backend}", s.apiCancelLogin)
	m.HandleFunc("POST /api/nodes/{id}/login/{backend}/code", s.apiLoginCode)
	m.HandleFunc("GET /api/settings/tools", s.apiToolVersions)
	m.HandleFunc("PUT /api/settings/tools", s.apiToolVersions)
	m.HandleFunc("PUT /api/settings/agent-models", s.apiAgentModels)
	m.HandleFunc("GET /api/runs/{id}", s.apiRun)
	m.HandleFunc("GET /api/runs/{id}/events", s.apiRunEvents)
	m.HandleFunc("POST /api/runs/{id}/message", s.apiRunMessage)
	m.HandleFunc("POST /api/runs/{id}/cancel", s.apiRunCancel)
	m.HandleFunc("POST /api/runs/{id}/restart", s.apiRunRestart)

	// Runner API
	m.HandleFunc("POST /api/runner/register", s.runnerRegister)
	m.HandleFunc("POST /api/runner/poll", s.runnerPoll)
	m.HandleFunc("POST /api/runner/runs/{id}/events", s.runnerEvents)
	m.HandleFunc("POST /api/runner/runs/{id}/finish", s.runnerFinish)
	m.HandleFunc("POST /api/agent/call", s.agentCall)
	m.HandleFunc("POST /api/runner/load", s.runnerLoad)
	m.HandleFunc("POST /api/runner/claude-login", s.runnerLogin)
	m.HandleFunc("POST /api/runner/backends", s.runnerBackends)
	m.HandleFunc("POST /api/runner/projects/{slug}/chat", s.machineChat)
	m.HandleFunc("POST /api/projects/{slug}/chat", s.machineChat)

	// Runner distribution
	m.HandleFunc("GET /install.sh", s.installScript)
	m.HandleFunc("GET /download/{file}", s.download)

	sub, _ := fs.Sub(webFS, "web")
	files := http.FileServer(http.FS(sub))
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			httpErr(w, 404, "no such API endpoint or method")
			return
		}
		// SPA: anything that isn't a static asset gets index.html
		if r.URL.Path != "/" && !strings.Contains(filepath.Base(r.URL.Path), ".") {
			r.URL.Path = "/"
		}
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

// ---- helpers --------------------------------------------------------------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func httpErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func readJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 50<<20)).Decode(v)
}

// ---- event hub (SSE) --------------------------------------------------------

type event struct {
	Type      string `json:"type"`
	ProjectID int64  `json:"project_id,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	Data      any    `json:"data,omitempty"`
}

type hub struct {
	mu   sync.Mutex
	subs map[chan hubMsg]struct{}
}

// hubMsg is an event for the browsers; project events only reach people who
// may read that project.
type hubMsg struct {
	project int64
	b       []byte
}

func newHub() *hub { return &hub{subs: map[chan hubMsg]struct{}{}} }

func (s *Server) emit(e event) {
	b, _ := json.Marshal(e)
	m := hubMsg{e.ProjectID, b}
	s.hub.mu.Lock()
	for c := range s.hub.subs {
		select {
		case c <- m:
		default: // slow client: drop
		}
	}
	s.hub.mu.Unlock()
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	c := make(chan hubMsg, 512)
	a := accessFrom(r)
	reload := time.NewTicker(30 * time.Second) // rights changed meanwhile
	defer reload.Stop()
	s.hub.mu.Lock()
	s.hub.subs[c] = struct{}{}
	s.hub.mu.Unlock()
	defer func() {
		s.hub.mu.Lock()
		delete(s.hub.subs, c)
		s.hub.mu.Unlock()
	}()
	w.Write([]byte("retry: 2000\n\n"))
	fl.Flush()
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-reload.C:
			if a != nil && a.user != nil && a.token == nil {
				a = s.userAccess(a.user)
			}
		case m := <-c:
			if m.project != 0 && !a.canRead(m.project) {
				continue
			}
			w.Write([]byte("data: "))
			w.Write(m.b)
			w.Write([]byte("\n\n"))
			fl.Flush()
		case <-t.C:
			w.Write([]byte(": ping\n\n"))
			fl.Flush()
		}
	}
}

// ---- node command queues ------------------------------------------------------

func (s *Server) enqueue(nodeID string, c proto.Command) {
	s.mu.Lock()
	s.queues[nodeID] = append(s.queues[nodeID], c)
	ch := s.notify[nodeID]
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *Server) drain(nodeID string) []proto.Command {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[nodeID]
	delete(s.queues, nodeID)
	return q
}

// enqueueOnce adds a command unless an identical one is already waiting.
func (s *Server) enqueueOnce(nodeID string, c proto.Command) {
	s.mu.Lock()
	for _, q := range s.queues[nodeID] {
		if q.Type == c.Type && q.RunID == c.RunID {
			s.mu.Unlock()
			return
		}
	}
	s.mu.Unlock()
	s.enqueue(nodeID, c)
}

// requeue puts undelivered commands back at the front of the queue.
func (s *Server) requeue(nodeID string, cmds []proto.Command) {
	s.mu.Lock()
	s.queues[nodeID] = append(append([]proto.Command{}, cmds...), s.queues[nodeID]...)
	s.mu.Unlock()
}

func (s *Server) pollStarted(nodeID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.polls[nodeID]++
	g := s.polls[nodeID]
	if ch := s.notify[nodeID]; ch != nil { // wake an older poll so it exits
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return g
}

func (s *Server) currentPoll(nodeID string, gen int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.polls[nodeID] == gen
}

// superseded: the server no longer wants this session to run — it ended in
// the server's view, or its issue has moved on to another session or none.
func (s *Server) superseded(runID string) bool {
	run, err := s.runByID(runID)
	if err != nil {
		return false // unknown to us: leave it alone
	}
	if run.Status != "running" {
		// ended here, still alive on the runner — but runs reporting their
		// result are also listed as active, so only once the result is overdue
		return run.EndedAt > 0 && now()-run.EndedAt > 30_000
	}
	if run.IssueID == nil {
		return false
	}
	var cur string
	if s.db.QueryRow(`SELECT run_id FROM issues WHERE id=?`, *run.IssueID).Scan(&cur) != nil {
		return true // issue deleted
	}
	return cur != runID
}

// workAvailable wakes all pollers so they re-try claiming.
func (s *Server) workAvailable() {
	s.mu.Lock()
	close(s.workCh)
	s.workCh = make(chan struct{})
	s.mu.Unlock()
}

// onPush runs after anything changed refs in a repo (git push or a server merge).
func (s *Server) onPush(key string) {
	var id int64
	s.db.QueryRow(`SELECT id FROM projects WHERE slug=?`, strings.SplitN(key, "/", 2)[0]).Scan(&id)
	s.emit(event{Type: "repo", ProjectID: id})
	s.mirrorsChanged(key)
}

// reaper releases work held by nodes that disappeared.
func (s *Server) reaper() {
	started := now()
	t := time.NewTicker(15 * time.Second)
	for range t.C {
		// Right after a restart every machine looks stale (last_seen is from
		// before the downtime): give the runners time to reconnect first.
		if now()-started < 120_000 {
			continue
		}
		pruneAgentCalls(s)
		s.reapStale(now() - 90_000)
	}
}

// reapStale ends the runs of machines not seen since cutoff, or gone entirely.
func (s *Server) reapStale(cutoff int64) {
	// Includes runs whose machine row is gone (removed, or replaced by a
	// re-enrollment): nothing would ever end them, and they would hold
	// their issue forever (an issue waits until no session of it runs).
	rows, err := s.db.Query(`SELECT r.id FROM runs r LEFT JOIN nodes n ON n.id=r.node_id WHERE r.status='running' AND (n.id IS NULL OR n.last_seen < ?)`, cutoff)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		s.finishRun(id, proto.RunFinish{Status: "lost", Error: "machine went offline or was removed"})
	}
}

// renameOldDB takes over the database of a server from before the rename
// (MultiClaude). The server is not running, so its files can be moved.
func renameOldDB(dataDir string) error {
	old, cur := filepath.Join(dataDir, "multiclaude.db"), filepath.Join(dataDir, "mgent.db")
	if _, err := os.Stat(cur); err == nil {
		return nil
	}
	if _, err := os.Stat(old); err != nil {
		return nil
	}
	for _, suffix := range []string{"-wal", "-shm", ""} { // the main file last: until then the old name stays complete
		if err := os.Rename(old+suffix, cur+suffix); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("renaming the database to mgent.db: %w", err)
		}
	}
	log.Printf("renamed the database %s to mgent.db", old)
	return nil
}
